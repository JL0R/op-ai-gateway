# Codex image generation and standalone web search — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Codex (desktop/CLI) behind the gateway can generate and edit images
(`gpt-image-2`) via an OpenAI subscription or a token-chosen local image
mapping, and its standalone web search (`POST /v1/alpha/search`) works; and
gateway-connect switches Codex's image tool on when the token can use it.

**Architecture:** Phase 1 makes an OpenAI subscription account serve a
synthetic `gpt-image-2` image row, relayed by native passthrough to
`https://chatgpt.com/backend-api/codex/images/{generations,edits}` (JSON
edits). Phase 2 adds the per-token `codex_image_target` setting that can pin
`gpt-image-2` to a local mapping (with sd-server adaptation) or switch it off.
Phase 3 adds `/v1/alpha/search` with the per-token `codex_search_mode`
(vendor relay or the gateway's built-in web search). Phase 4 adds
`GET /v1/codex/features` and the gateway-connect header.

**Tech Stack:** Go 1.25+ (backend, `net/http` mux, SQLite/Postgres via one
migration list), React/TypeScript portal (vitest), gateway-connect Go module.

**Spec:** `docs/superpowers/specs/2026-12-23-codex-imagegen-websearch-design.md`
(read §2.3 for the captured wire formats, §7 for the design, §8 for the
author's calls).

All backend paths are relative to `gateway/backend/internal/`; frontend paths
to `gateway/frontend/src/`; connect paths to `gateway-connect/internal/`.

## Global Constraints

- Image model name is the literal `gpt-image-2` (Codex constant); upstream
  answers `model:"gpt-image-2-codex"` — pass it through.
- Subscription image endpoints: `POST <Endpoint>/images/generations` and
  `POST <Endpoint>/images/edits`, Endpoint `https://chatgpt.com/backend-api/codex`
  (no `/v1`). Search: `POST <Endpoint>/alpha/search`.
- No client header is forwarded upstream on image or search calls (spec §7.1
  result). The gateway sends only its existing subscription headers
  (bearer, `chatgpt-account-id`, `originator: codex_cli_rs`,
  `OpenAI-Beta: responses=experimental`).
- Never forward `Authorization`, `x-openai-actor-authorization`, cookies.
- gateway-connect header: `x-openai-actor-authorization: op-ai-gateway`.
- Token settings: `codex_image_target` ∈ {`auto`, `mapping:<id>`, `off`},
  default `auto`; `codex_search_mode` ∈ {`auto`, `gateway`, `vendor`, `off`},
  default `auto`. `auto` for images = ordinary name resolution (no change
  for existing tokens).
- Migrations are append-only in `store/migrate.go`; highest on main
  2026-12-23 is 161 (re-checked after merging origin/main 2026-12-23). Phase 2 adds 162, Phase 3 adds 163. Re-check the
  highest number after merging origin/main before the PR.
- Bumping the migration count renames the data-model anchor
  `#4-migration-history-<N>-migrations`; update every link
  (`make lint-docs` catches misses).
- New ADR number: next free at merge time (ADR-184 is highest on main after the merge; use ADR-185
  2026-12-23).
- Repo-facing text (code comments, commits, PRs, docs) in English; no
  Claude co-author trailer; no LAN host names.
- **One PR for all four phases** (user decision 2026-12-23), on branch
  `feat/codex-imagegen-websearch`. Each phase's docs task writes its durable
  content into `docs/architecture/`; only after Task 17 are
  `docs/superpowers/` and `docs/implementation-status.md` deleted and the PR
  opened. Docs tasks 5, 10, 14 commit but never open a PR.
- One new ADR for the whole feature (Task 5 creates it, Tasks 10/14/17
  extend it), number = highest on main + 1 at PR time.

## Review Focus

1. **An image response overwrites the account's Codex usage snapshot.** The
   image reply carries `x-codex-*` with `x-codex-active-limit: imagegen_premium`
   and all-zero percentages; `scrapeVendorAccountUsage` would store 0 % for
   the account. Expected: an image or search response never changes the
   account's stored Codex window snapshot. (Task 3 test.)
2. **A large JSON edit body.** Codex sends up to 5 images at ~1.2 MB each in
   one JSON body. Expected: accepted under the existing 32 MiB edit limit;
   a body over the limit gets the existing size error, not a JSON parse
   error. (Task 4 test.)
3. **Existing subscription accounts before their next model refresh.** The
   synthetic row arrives at store time. Expected: a refresh adds it, and a
   refresh never drops it even if the vendor's listing changes. (Task 2 test.)
4. **`gpt-image-2` with `codex_image_target=mapping:<id>` whose mapping later
   lapses** (deleted, image capability withdrawn, principal loses access).
   Expected: a request gets the normal no-route error, not a different
   model; the token DTO marks the setting lapsed. (Tasks 6 and 7 tests.)
5. **Web search when the token has no hosted web search instance.**
   Expected: `200 {"output":"Web search is not set up for this token …"}`,
   never 4xx/5xx (Codex would retry or surface a transport error). (Task 13
   test.)

---

## Phase 1 — `gpt-image-2` on the OpenAI subscription 

### Task 1: Routing — OpenAI subscription accounts serve image rows

**Files:**
- Modify: `routing/vendor_copilot.go` (`copilotRowServesImages` → `vendorRowServesImages`, `IsVendorImageModel`)
- Create: `routing/vendor_openai_images.go`
- Modify: `routing/resolver.go:1411-1413` (guard in `vendorAccountUsable`), `routing/resolver.go:1504-1550` (`vendorAccountModelTarget` images branch)
- Modify: `routing/resolver_vendor_group.go` (same branch for group members, ~:124, :162-171)
- Test: `routing/vendor_openai_images_test.go`; update `routing/vendor_copilot_test.go:693` (`TestVendorImagesOnlyCopilot`)

**Interfaces:**
- Produces:
  - `func vendorRowServesImages(m VendorAccountModel, capability string) bool` (rename; same body as `copilotRowServesImages`; update all callers).
  - `func IsOpenAISubscriptionAccount(acc VendorAccount) bool` — `acc.Vendor == VendorOpenAI && acc.AuthType == VendorAuthSubscription`.
  - `IsVendorImageModel(acc, m, capability)` = `(IsCopilotVendor(acc.Vendor) || IsOpenAISubscriptionAccount(acc)) && vendorRowServesImages(m, capability)`.
  - `const OpenAISubscriptionImageModel = "gpt-image-2"`.
  - `func openAISubscriptionImageTarget(acc VendorAccount, m VendorAccountModel, model, apiFlavor, capability string) (Target, bool)` — ok=false unless `IsVendorImageModel`; otherwise the fields of `vendorSubscriptionOpenAITarget(acc, m, model, apiFlavor, "")` with `APIFlavors = []string{APIFlavorOpenAIImages}` and `ResponsesMode` zero.

- [ ] **Step 1: Write failing tests** in `vendor_openai_images_test.go`:
  - `TestOpenAISubscriptionImageTarget`: row `{UpstreamModel:"gpt-image-2", Endpoints:[CopilotEndpointImagesGenerations, CopilotEndpointImagesEdits]}` on an OpenAI subscription account → ok, `Provider==ProviderVendorOpenAISubscription`, `Endpoint=="https://chatgpt.com/backend-api/codex"`, `Subscription`, `APIFlavors==[openai_images]`, `ProviderModel=="gpt-image-2"`, `ExtraHeaders["originator"]=="codex_cli_rs"`.
  - `TestOpenAIAPIKeyAccountServesNoImages`: same row on an api-key OpenAI account → `IsVendorImageModel` false.
  - `TestResolveImagesOnOpenAISubscription`: MemoryStore with one subscription account and that row, request `{Model:"gpt-image-2", APIFlavor:openai_images, RequiredCapabilities:["image"]}` resolves to the subscription target; with `["image_edit"]` too.
  - Change `TestVendorImagesOnlyCopilot` so `acc_b_oaisub` with an image row is admitted, api-key/Anthropic/Gemini still refused.
- [ ] **Step 2:** `cd gateway/backend && go test ./internal/routing/ -run 'OpenAISubscriptionImage|OpenAIAPIKeyAccountServesNoImages|ResolveImagesOnOpenAISubscription|VendorImagesOnlyCopilot'` → FAIL.
- [ ] **Step 3: Implement** the interfaces above; guard becomes `return IsCopilotVendor(acc.Vendor) || IsOpenAISubscriptionAccount(acc)`; `vendorAccountModelTarget`'s images branch dispatches to `openAISubscriptionImageTarget` for subscription accounts, `copilotImageTarget` otherwise; same in the group member path.
- [ ] **Step 4:** rerun → PASS; `go test ./internal/routing/...` → PASS.
- [ ] **Step 5: Commit** `feat(routing): let an OpenAI subscription account serve gpt-image-2 image rows`.

### Task 2: Portal — synthetic `gpt-image-2` row and listing

**Files:**
- Modify: `portal/service_vendor_discovery.go:441` (`storeDiscoveredVendorModels`), next to `withOpenAIDecisionModelRows` (:420)
- Modify: `portal/vendor_catalog.go:64` (create-time seed for OpenAI subscription)
- Modify: `portal/service_vendor_listing.go:440-470` (`vendorModelServedFlavors` / `vendorAccountServedFlavors`)
- Test: `portal/service_vendor_openai_images_test.go`; `gateway/vendor_openai_images_listing_test.go`

**Interfaces:**
- Consumes: Task 1 `IsOpenAISubscriptionAccount`, `OpenAISubscriptionImageModel`.
- Produces: `func withOpenAISubscriptionImageRow(acc routing.VendorAccount, rows []routing.VendorAccountModel) []routing.VendorAccountModel` — appends `{AccountID: acc.ID, GatewayModel: "gpt-image-2", UpstreamModel: "gpt-image-2", APIFlavor: routing.APIFlavorOpenAI, DisplayName: "GPT Image 2", Endpoints: [CopilotEndpointImagesGenerations, CopilotEndpointImagesEdits]}` for a subscription account unless a row with that UpstreamModel exists; no-op otherwise. Applied in the same chain as the decision rows (before `relabelVendorModels`, so the prefix applies) and in the create-time seed.

- [ ] **Step 1: Failing tests:**
  - `TestOpenAISubscriptionRefreshAddsImageRow`: refresh with a discovery stub listing only `gpt-6.2-sol` stores both rows; a second refresh with an empty-but-OK listing that still keeps rows keeps `gpt-image-2` (Review Focus 3); account prefix `oa/` → `GatewayModel=="oa/gpt-image-2"`.
  - `TestOpenAIAPIKeyRefreshAddsNoImageRow`.
  - `TestOpenAISubscriptionImageListing` (mirror `TestCopilotImageListing`, `service_vendor_copilot_listing_test.go:144`): the token's listing marks `gpt-image-2` image and image_edit; its served flavors contain `openai_images`; `ModelOfferingFor(token, "openai_images", ["image"])` lists it callable.
  - Gateway `TestOpenAISubscriptionImageModelsListing` (mirror `TestCopilotImageModelsListing`): `GET /v1/models?flavors=all` and the images listing show `gpt-image-2` with `capabilities.image` and `image_edit` true, `kind:"image"`; plain `GET /v1/models` (openai flavor only, what gateway-connect reads) does not list it.
- [ ] **Step 2:** run → FAIL.
- [ ] **Step 3: Implement** `withOpenAISubscriptionImageRow`; `vendorModelServedFlavors` returns `[openai_images]` for a subscription image row (`routing.IsVendorImageModel` with either capability) and keeps `[openai]` for the rest.
- [ ] **Step 4:** `go test ./internal/portal/... ./internal/gateway/ -run 'OpenAISubscription|CopilotImage'` → PASS.
- [ ] **Step 5: Commit** `feat(portal): list gpt-image-2 for OpenAI subscription accounts`.

### Task 3: Gateway — generations relay to the ChatGPT backend

**Files:**
- Modify: `gateway/native_passthrough.go:243-270` (`upstreamPath`), `:1336-1374` (rate-limit header branch)
- Modify: `gateway/vendor_usage_scrape.go:60` (skip for images/search)
- Create: `gateway/images_usage_tail.go`
- Test: `gateway/vendor_openai_images_test.go`

**Interfaces:**
- Consumes: Tasks 1–2.
- Produces:
  - `func isOpenAISubscriptionTarget(t routing.Target) bool` — `t.Subscription && t.Provider == routing.ProviderVendorOpenAISubscription`.
  - `upstreamPath` for `apiFlavorImages`: subscription target → `"/images/generations"` / `"/images/edits"`; others unchanged.
  - `type imagesUsageTail struct` with `feed(chunk []byte)` and `usage() (in, out int, ok bool)` — keeps the last 8 KiB of the body and parses the top-level `"usage":{…}` object (`input_tokens`, `output_tokens`) at the end.

- [ ] **Step 1: Failing tests** (`newOpenAISubscriptionImagesE2E` modelled on `newCopilotImagesE2E` in `vendor_copilot_images_test.go`, stub upstream answers the captured shape from spec §2.3 with `usage{input_tokens:41, output_tokens:515}` and the `x-codex-*` headers incl. `x-codex-active-limit: imagegen_premium`):
  - `TestOpenAISubscriptionImageGenerationRelay`: client `POST /v1/images/generations` with Codex's body → stub sees path `/backend-api/codex/images/generations`, bearer and `chatgpt-account-id` from the account, `originator: codex_cli_rs`, body `model:"gpt-image-2"`, and **no** `x-codex-image-turn-id`, `x-codex-turn-metadata`, `x-openai-actor-authorization` even when the client sent them; client gets 200 with `data[0].b64_json`, `generation_id`, `encrypted_edit_state` byte-identical.
  - `TestOpenAISubscriptionImageUsageRow`: usage row billing quantity 1, input/output tokens 41/515, vendor account attribution.
  - `TestOpenAISubscriptionImageKeepsAccountSnapshot` (Review Focus 1): account has a stored Codex snapshot at 40 %; after an image call it is still 40 %.
  - `TestOpenAISubscriptionImageLimitHeadersReachClient`: the client response carries the upstream `x-codex-active-limit` and `x-codex-primary-used-percent` (same entitlement gating as the Responses passthrough, `rateLimitFiguresEntitled`).
  - `TestOpenAISubscriptionImageUpstreamError`: stub 429 JSON → client gets the normalised OpenAI error with 429, billing quantity 0.
- [ ] **Step 2:** run → FAIL.
- [ ] **Step 3: Implement**: path case; feed `imagesUsageTail` alongside `imagesDataCounter` for subscription targets and set the row's tokens; extend the `openai_responses` rate-limit forwarding branch to `apiFlavorImages` on subscription targets; skip `scrapeVendorAccountUsage` for an OpenAI subscription target when `req.APIFlavor` is the images flavor (and, from Task 12, on `endpointAlphaSearch`); Copilot image calls keep today's scrape.
- [ ] **Step 4:** `go test ./internal/gateway/ -run 'OpenAISubscriptionImage|CopilotImage'` → PASS.
- [ ] **Step 5: Commit** `feat(gateway): relay gpt-image-2 generations to the ChatGPT backend`.

### Task 4: Gateway — JSON image edits

**Files:**
- Modify: `gateway/images_edit_handler.go:195` (`handleOpenAIImagesEdit`), `:285` (`parseImageEditForm` caller), `:743` (`relayImageEdit`)
- Create: `gateway/images_edit_json.go`
- Test: `gateway/images_edit_json_test.go`

**Interfaces:**
- Produces:
  - `type imageEditJSON struct { Images []imageEditJSONRef; Prompt, Model, Size, Quality, Background string; N *int; raw []byte }`, `type imageEditJSONRef struct { ImageURL string \`json:"image_url"\`; FileID string \`json:"file_id"\` }`.
  - `func parseImageEditJSON(raw []byte) (imageEditJSON, error)` — prompt required, 1–16 images, each exactly one of `image_url` (must be a `data:image/{png,jpeg,webp};base64,` URL) or `file_id`; errors are `invalidImageEdit(...)`.
  - `func multipartEditToJSON(form imageEditForm) ([]byte, error)` — files → data URLs, text fields copied, mask dropped (as for Copilot, `images_edit_handler.go:791`).
  - Dispatch rule in `relayImageEdit`: subscription target → JSON body (client JSON relayed as is with `rewriteModelField`; client multipart converted via `multipartEditToJSON`), `contentType "application/json"`. Any other target with a JSON body → 400 `images.edit_json_unsupported` (Phase 2, Task 8, replaces this with a conversion).
- [ ] **Step 1: Failing tests:**
  - `TestOpenAISubscriptionImageEditJSONRelay`: Codex's captured edit body (one data URL) → stub sees `POST /backend-api/codex/images/edits`, `content-type: application/json`, `images[0].image_url` unchanged.
  - `TestOpenAISubscriptionImageEditMultipartBecomesJSON`: a multipart edit (portal chat shape from `buildImageEditBody`) → stub sees JSON with one data URL per file part and no mask.
  - `TestImageEditJSONFiveLargeImages` (Review Focus 2): 5 × 1.2 MB data URLs → 200; a body over `imageEditBodyLimit()` → the existing body-too-large error.
  - `TestImageEditJSONValidation`: missing prompt, zero images, `image_url` not a data URL, both fields set → 400 with `invalidImageEdit` codes.
  - `TestImageEditJSONToLocalTargetRefused`: JSON edit resolving to an sd-server mapping → 400 `images.edit_json_unsupported`.
- [ ] **Step 2:** run → FAIL.
- [ ] **Step 3: Implement** the content-type branch (`application/json` → `parseImageEditJSON`, else existing multipart path) and the dispatch rule.
- [ ] **Step 4:** `go test ./internal/gateway/ -run 'ImageEdit|OpenAISubscriptionImage|CopilotImage'` → PASS.
- [ ] **Step 5: Commit** `feat(gateway): accept JSON image edits and relay them to the ChatGPT backend`.

### Task 5: Phase 1 docs and verification

**Files:** `docs/architecture/cross-cutting/external-vendor-accounts.md` (subscription image row, endpoints, no forwarded client headers, snapshot rule), `docs/architecture/cross-cutting/compatibility-and-inference.md` (JSON edits), `docs/architecture/reference/api-surface.md` and `openapi.yaml` (edits accept JSON), `docs/architecture/09-architecture-decisions.md` (new ADR: subscription images by passthrough, synthetic row, approach B rejected).

- [ ] **Step 1:** write the docs; `make lint-docs` → PASS.
- [ ] **Step 2:** `make test-go`, `make lint` → PASS; run archtest (`go test ./internal/archtest/...`) yourself.
- [ ] **Step 3:** live check: one `gpt-image-2` generation and one edit through a dev gateway with the user's subscription account (the user connects the account; agent enters no credentials).
- [ ] **Step 4: Commit** `docs: describe gpt-image-2 on the OpenAI subscription`.

## Phase 2 — `codex_image_target` and local image models 

### Task 6: Token setting `codex_image_target` (backend)

**Files:**
- Modify: `store/migrate.go` (migration 162 `token_codex_image_target`: `addColumnIfMissing(ctx, tx, dl, "api_tokens", "codex_image_target text not null default 'auto'")`)
- Modify: `store/models.go:243` (`TokenRecord.CodexImageTarget string`), `store/sqlite_token.go` (create :56/:91, select :129, update :241/:248, `resolveBearer` :414, `scanToken` :538), `portal/memory_directory.go` (:172, :238, :335, :372)
- Modify: `auth/token_store.go:112` (`Token.CodexImageTarget string`), `portal/service.go:6877` (`authTokenFromRecord`)
- Create: `portal/service_codex_image_target.go`
- Modify: DTOs/requests in `portal/service.go` (1536, 1688, 1764, 6897) and `portal/service_services.go` (130, 193, 250, 1413); create/update call sites (service.go:2519/2776, service_services.go:869/1035)
- Modify: `gateway/portal_token_endpoints.go:80-86, 266`, `gateway/portal_service_endpoints.go:353`
- Test: `store/migration162_token_codex_image_target_test.go`, `portal/service_codex_image_target_test.go`, `gateway/portal_codex_image_target_http_test.go`; extend `store/schema_column_coverage_test.go:295` and `store/conformance_test.go:6650`

**Interfaces:**
- Produces:
  - `func normalizeCodexImageTarget(v string) string` (store; unknown → `"auto"`, mirrors `normalizeAgentAccess` at `sqlite_token.go:585`).
  - `var ErrTokenCodexImageMappingInvalid = errors.New("token.codex_image_mapping_invalid")`, `var ErrTokenCodexImageTargetInvalid = errors.New("token.codex_image_target_invalid")` — both 400.
  - `func (s *Service) prepareCodexImageTarget(ctx context.Context, record store.TokenRecord, req *string) (string, error)` — nil keeps, `""` means `auto`; a changed `mapping:<id>` must name a mapping the token's principal reaches for its `GatewayModelName` with flavor `openai_images` (`Resolver.ReachableCandidates`) and whose capability rows have `image` = yes.
  - `func (s *Service) codexImageTargetActive(ctx context.Context, record store.TokenRecord) (bool, error)` — false for a lapsed mapping.
  - DTO fields `codex_image_target` (string) and `codex_image_target_active` (bool); request fields `*string` `codex_image_target`.
- [ ] **Step 1: Failing tests:** migration adds the column with default `auto` on both dialects (Postgres leg with DSN as in CI); `TestCodexImageTargetValidation` (unknown value → `token.codex_image_target_invalid`; foreign or non-image mapping → `token.codex_image_mapping_invalid`; unchanged stored value accepted even if lapsed); `TestCodexImageTargetActiveFlag` (deleted mapping → active false — Review Focus 4); HTTP create/patch round trip for user and service tokens; `LookupBearer` carries the field into `auth.Token`.
- [ ] **Step 2:** run → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `go test ./internal/store/... ./internal/portal/... ./internal/gateway/ -run 'CodexImageTarget|Migration162|SchemaColumn|Conformance'` → PASS (Postgres leg included).
- [ ] **Step 5: Commit** `feat(tokens): add the codex_image_target token setting`.

### Task 7: Apply the setting to `gpt-image-2` requests

**Files:**
- Modify: `inference/types.go:239` (`Request.MappingOverrideID string`)
- Modify: `routing/resolver.go:879` (`Resolve` branch) — Create: `routing/resolver_mapping_override.go`
- Create: `gateway/codex_image_target.go`; Modify: `gateway/images_handler.go:535` (`relayImages`), `gateway/images_edit_handler.go:743` (`relayImageEdit`)
- Test: `routing/resolver_mapping_override_test.go`, `gateway/codex_image_target_test.go`

**Interfaces:**
- Produces:
  - `func (r *Resolver) resolveMappingOverride(ctx context.Context, token auth.Token, req inference.Request, apiFlavor string, now time.Time) (Target, error)` — `MappingByID` → `ActiveMappingsForModel(mapping.GatewayModelName, apiFlavor)` → keep `c.Mapping.ID == req.MappingOverrideID` → `filterProvisioned`, `filterServesEndpoint`, `filterCapable` → `selectPinned` → `targetFrom`; none left → `ErrNoModelRoute`.
  - `func applyCodexImageTarget(token auth.Token, req inference.Request) (inference.Request, error)` — only when `req.Model == routing.OpenAISubscriptionImageModel` (bare name): `off` → `routing.ErrNoModelRoute`; `mapping:<id>` → `req.MappingOverrideID = id`, `req.RequestedModel = req.Model`; `auto` → unchanged.
  - `Target.ViaCodexImageTarget bool` (routing.Target) set by `resolveMappingOverride`, read by Task 8.
- [ ] **Step 1: Failing tests:** `auto` + subscription row → subscription target (unchanged); `off` + subscription row → no-route error; `mapping:<id>` + subscription row → the local mapping; `oa/gpt-image-2` with `off` → still the subscription (prefixed names never affected); `mapping:<id>` whose mapping was deleted → no-route (Review Focus 4); principal without provisioning access to the mapping's server → no-route.
- [ ] **Step 2:** run → FAIL. **Step 3:** implement. **Step 4:** `go test ./internal/routing/... ./internal/gateway/ -run 'MappingOverride|CodexImageTarget'` → PASS.
- [ ] **Step 5: Commit** `feat(gateway): route gpt-image-2 by the token's codex_image_target`.

### Task 8: Local adaptation (generations fields, JSON edit → multipart)

**Files:**
- Create: `gateway/images_codex_local.go`; Modify: `relayImages`, `relayImageEdit` (replace Task 4's `images.edit_json_unsupported` refusal)
- Test: `gateway/images_codex_local_test.go`

**Interfaces:**
- Consumes: Task 7 `Target.ViaCodexImageTarget`; `writeImageFilePart` / `imageEditFilenames` (`gateway/chat_runs_images.go`).
- Produces:
  - `func stripCodexOnlyImageFields(raw []byte) []byte` — removes `background`, `quality`, and `size` when it is `"auto"`; keeps every other value raw. Applied only when `target.ViaCodexImageTarget`.
  - `func jsonEditToMultipart(edit imageEditJSON) (body []byte, contentType string, err error)` — decodes data URLs into `image` / `image[]` parts; a `file_id` → 400 `images.edit_file_id_unsupported`; text fields `prompt`, `n`, `size` (not `auto`), `model`. Used for every non-subscription target with a JSON body; `image_edit_drop_first` still applies afterwards.
- [ ] **Step 1: Failing tests:** sd-server stub sees no `background`/`quality`/`size` for a Codex generation via the setting, but a non-Codex request through the same mapping keeps its `size`; a Codex JSON edit reaches the stub as multipart with the decoded PNG; `file_id` → 400; the per-mapping drop-first still drops `data[0]`; a JSON edit to a Copilot row arrives as multipart.
- [ ] **Step 2–4:** fail, implement, `go test ./internal/gateway/ -run 'CodexLocal|ImageEdit|DropFirst'` → PASS.
- [ ] **Step 5: Commit** `feat(gateway): adapt Codex image requests for local image models`.

### Task 9: Portal UI for `codex_image_target`

**Files:**
- Create: `components/TokenCodexImageField.tsx`, test `components/TokenList.codexImage.test.tsx`
- Modify: `components/TokenList.tsx` (state :272, draft :454, create :499, update :539, render near :1046), `components/ServiceTokensSection.tsx` (:210, :267, :300, :353, :402, :828), `api/tokens.ts` (63, 159, 213), `api/services.ts` (90, 139), `i18n.ts` (en ~12902, de ~6557)

**Interfaces:**
- Produces: `export function TokenCodexImageField({t, idPrefix, value, onChange, loadImageMappings, token}: Readonly<{t: Translation; idPrefix: string; value: string; onChange: (next: string) => void; loadImageMappings: () => Promise<{id: string; name: string}[]>; token?: {codex_image_target?: string; codex_image_target_active?: boolean}}>)` — a select: "Automatic (by model name)" = `auto`, one entry per image mapping = `mapping:<id>`, "Off" = `off`; lapsed marker like `TokenHostedWebSearchField`. i18n keys `tokenCodexImageLabel`, `…Note`, `…Auto`, `…Off`, `…Lapsed` (en + de; label "Codex image generation" / "Codex-Bildgenerierung").
- [ ] **Step 1: Failing tests:** offers the token's image mappings and sends `mapping:<id>` on create; a plain save sends a lapsed value back unchanged; "Off" sends `off`; service token dialog sends the field.
- [ ] **Step 2–4:** fail, implement, `cd gateway/frontend && npm test -- TokenList.codexImage ServiceTokensSection && npm run build && npm run lint && npm run format:check` → PASS.
- [ ] **Step 5: Commit** `feat(portal): token setting for Codex image generation`.

### Task 10: Phase 2 docs and verification

**Files:** `docs/architecture/cross-cutting/security-auth-rbac.md` (§4 new "#### Codex image target per token"), `docs/architecture/reference/data-model.md` (migration 162 row, count heading, `api_tokens` row; fix renamed anchor links), `docs/architecture/cross-cutting/compatibility-and-inference.md` (local adaptation), `README.md` if the token dialog screenshot changes.

- [ ] **Step 1:** docs; `make lint-docs` → PASS. **Step 2:** `make test`, `make lint`, frontend checks → PASS. **Step 3: Commit** `docs: describe codex_image_target`.

## Phase 3 — `/v1/alpha/search` 

### Task 11: Token setting `codex_search_mode`

Same shape as Task 6 (backend) + Task 9 (UI), migration 163 `token_codex_search_mode` (`codex_search_mode text not null default 'auto'`), values `auto|gateway|vendor|off`, error `token.codex_search_mode_invalid`, `normalizeCodexSearchMode`, DTO/request field `codex_search_mode`, no lapse flag. UI component `TokenCodexSearchField` (select: "Automatic (OpenAI searches for subscription models, otherwise the gateway)", "Gateway web search", "OpenAI", "Off"; i18n `tokenCodexSearch*`).

- [ ] **Step 1:** failing migration/validation/HTTP/UI tests mirroring Tasks 6 and 9. **Step 2–4:** fail, implement, run the same commands → PASS. **Step 5: Commit** `feat(tokens): add the codex_search_mode token setting`.

### Task 12: Endpoint and vendor relay

**Files:**
- Create: `gateway/codex_search_handler.go`; Modify: `gateway/server.go:1992` (`routes`: `/v1/alpha/search`, `/openai/v1/alpha/search`), `gateway/session_extract.go:26-40` (`endpointAlphaSearch`), `gateway/native_passthrough.go` (`upstreamPath`: `endpointAlphaSearch` → `"/alpha/search"`; usage scanner nil; no account-snapshot scrape)
- Test: `gateway/codex_search_handler_test.go`

**Interfaces:**
- Produces:
  - `type codexSearchRequest struct { ID, Model string; Commands codexSearchCommands \`json:"commands"\` }`, `type codexSearchCommands struct { SearchQuery []codexSearchQuery \`json:"search_query"\`; Open []codexSearchOpen \`json:"open"\`; Find []codexSearchFind \`json:"find"\`; Other map[string]json.RawMessage \`json:"-"\` }` (unknown commands collected for the "not supported" note), `codexSearchQuery{Q string; Recency *int; Domains []string}`, `codexSearchOpen{RefID string \`json:"ref_id"\`; Lineno *int}`, `codexSearchFind{RefID, Pattern string}`.
  - `type codexSearchResponse struct { Output string \`json:"output"\`; Results []codexSearchResult \`json:"results"\` }`, `codexSearchResult{Type string ("text_result"); Domain, RefID, Title, URL, Snippet string}` (no `encrypted_output` on the gateway path).
  - `func (s *Server) handleCodexAlphaSearch(w http.ResponseWriter, r *http.Request)` — `requireMethod POST`, `requireAnyScope(scopeGatewayUse, scopeLLMInvoke)`, `readRawJSON`; mode by `token.CodexSearchMode`: `off` → 200 output "Web search is switched off for this token."; `vendor`/`auto` → resolve `Model` as an `openai_responses` request (`inferencePreflight` with `inferenceShape{apiFlavor: openai_responses, endpoint: endpointAlphaSearch, model}`); target `isOpenAISubscriptionTarget` → `proxyNative` with `path "/alpha/search"`, raw body (model rewritten to the provider model); otherwise, and for `gateway`, → Task 13.
- [ ] **Step 1: Failing tests:** `auto` + `gpt-6.2-sol` on a subscription → stub sees `POST /backend-api/codex/alpha/search` with the captured body (spec §2.3), no client `x-codex-*` headers, client gets `{output, encrypted_output, results}` unchanged; `auto` + a local model → gateway path (stubbed); `vendor` + local model → gateway path (spec §8); `off` → 200 with the off text; missing scope → 403; the account snapshot is unchanged after a vendor search; the usage row has zero tokens and the vendor account.
- [ ] **Step 2–4:** fail, implement, `go test ./internal/gateway/ -run CodexSearch` → PASS.
- [ ] **Step 5: Commit** `feat(gateway): serve Codex's /v1/alpha/search by vendor relay`.

### Task 13: Gateway search (S1)

**Files:**
- Create: `gateway/codex_search_gateway.go`; Modify: `gateway/hosted_search.go:172` (extract the instance lookup), `mcpgw/types.go:18-24` (`EndpointCodexSearch = "codex_alpha_search"`)
- Test: `gateway/codex_search_gateway_test.go`

**Interfaces:**
- Consumes: `s.mcp.CallServerTool(ctx, p, endpoint, serverID, tool string, args json.RawMessage)` (`mcpgw/inprocess.go:87`); `mcpconf.WithExtraFilters`; `websearch.Hit` from `Result.Structured`.
- Produces:
  - `func (s *Server) hostedSearchServer(ctx context.Context, token auth.Token) (routing.McpServer, string, bool)` — the instance lookup now inside `hostedSearchFor` (module on, granted, enabled, kind web search); the string is the inactive reason; `hostedSearchFor` calls it.
  - `func recencyFreshness(days *int) string` — nil/≤0 → ""; ≤1 "day"; ≤7 "week"; ≤31 "month"; ≤366 "year"; else "".
  - `func (s *Server) runCodexGatewaySearch(ctx context.Context, token auth.Token, req codexSearchRequest) codexSearchResponse` — at most 5 queries and 3 opens per request; `search_query` → `web_search {query, freshness}` with `Domains` as an allowlist filter; `open` → `web_fetch {url: ref_id}` (ref ids on this path are the result URL itself); `find` → `web_fetch` of `ref_id` then up to 20 lines containing `pattern` (case-insensitive); other commands → one line "<command> is not supported by this gateway's web search."; a tool error → its code in the output text, never a non-200.
  - Output text: per query a heading `Search: <q>`, then numbered `Title (URL)` + snippet lines; per open `Page: <url>` + the fetched text; results list `{type:"text_result", domain, ref_id:<url>, title, url, snippet}`.
- [ ] **Step 1: Failing tests:** one query with two hits → output and results as specified and one MCP call record with endpoint `codex_alpha_search`; recency 3 → freshness `week`; domains → allowlist filter reaches the provider stub; `open` with a URL returns page text; `weather` → not-supported line; no hosted web search instance → 200 "Web search is not set up for this token …" (Review Focus 5); provider rate-limited → 200 with `provider_rate_limited` in the output.
- [ ] **Step 2–4:** fail, implement, `go test ./internal/gateway/ -run 'CodexSearch|HostedSearch'` → PASS (hosted search golden tests unchanged).
- [ ] **Step 5: Commit** `feat(gateway): answer Codex web search with the gateway's web search`.

### Task 14: Phase 3 docs and verification

**Files:** `docs/architecture/cross-cutting/mcp-gateway.md` (new section after §13: Codex standalone search), `docs/architecture/reference/api-surface.md` + `openapi.yaml` (`/v1/alpha/search`), `security-auth-rbac.md` (setting), `data-model.md` (migration 163), ADR (S3 default; narrows ADR-168 for api-key/Copilot targets).

- [ ] **Step 1:** docs; `make lint-docs`. **Step 2:** `make test`, `make lint`, frontend checks, archtest. **Step 3:** live check with Codex (`gpt-6.2-sol`, header set by hand) on a dev gateway: one subscription search, one gateway search. **Step 4: Commit** `docs: describe Codex standalone web search`.

## Phase 4 — features endpoint and gateway-connect 

### Task 15: `GET /v1/codex/features`

**Files:** Create `gateway/codex_features_handler.go` (+ route in `server.go:1992`); test `gateway/codex_features_handler_test.go`.

**Interfaces:**
- Produces: `func (s *Server) handleCodexFeatures(w http.ResponseWriter, r *http.Request)` — GET, scopes as Task 12; answers `{"image_generation": bool, "web_search": bool}`. `image_generation` = `applyCodexImageTarget` succeeds and the server's `routing.Resolver.Resolve` (called directly, not via `resolveTarget`: no last-used write, no cost gate) resolves `{Model:"gpt-image-2", APIFlavor: openai_images, RequiredCapabilities:["image"]}`; `web_search` = `token.CodexSearchMode != "off"`.
- [ ] **Step 1: Failing tests:** subscription token → `{true,true}`; no image route → `image_generation:false`; `codex_image_target=off` with a subscription → false; `codex_search_mode=off` → `web_search:false`; no last-used-model write happens.
- [ ] **Step 2–4:** fail, implement, `go test ./internal/gateway/ -run CodexFeatures` → PASS. **Step 5: Commit** `feat(gateway): report Codex features per token`.

### Task 16: gateway-connect sets the actor header

**Files:** Modify `target/codex/gateway.go:351` (`gatewayProvider` gains a parameter), `:804` (`chooseSetupTarget`), `:668` (`runSetup`); Create `target/codex/features.go`; Test `target/codex/features_test.go`, extend `target/codex/gateway_test.go`; `gateway-connect/README.md:261-304`.

**Interfaces:**
- Produces:
  - `func FetchFeatures(ctx context.Context, provider map[string]any, timeout time.Duration) (Features, error)` — `GET <base_url>/codex/features` with the same auth and headers as `FetchModels` (`catalog.go:63`); 404 → `Features{}` and no error (older gateway).
  - `type Features struct { ImageGeneration, WebSearch bool }`.
  - `func gatewayProvider(existing *jsonobj.Object, base, token string, imageGeneration bool) *jsonobj.Object` — sets `http_headers["x-openai-actor-authorization"]="op-ai-gateway"` when true, deletes that key (and an empty `http_headers`) when false; all other headers kept.
- [ ] **Step 1: Failing tests:** setup against a stub returning `image_generation:true` writes the header and `setupVerified` passes; `false` removes a previously written header; 404 → no header, setup succeeds; an origin change drops old headers and then re-adds the actor header by the same rule; the header never appears in `gateway-switch-state.json` (`TestTokenNeverAppearsInArgvResultOrSwitchState` pattern).
- [ ] **Step 2–4:** fail, implement, `cd gateway-connect && go test ./...` → PASS.
- [ ] **Step 5:** README: Codex section explains the header, that `setup` must be re-run after the token's image setting changes. **Commit** `feat(gateway-connect): enable Codex image generation when the gateway serves it`.

### Task 17: Phase 4 docs and verification

**Files:** `docs/architecture/reference/api-surface.md` + `openapi.yaml` (`/v1/codex/features`), gateway-connect section of the architecture docs that covers connect (find via `grep -rn gateway-connect docs/architecture`).

- [ ] **Step 1:** docs; `make lint-docs`. **Step 2:** `make test`, `make lint`. **Step 3:** live check: `gateway-connect setup` for Codex on the user's machine (user runs it), Codex desktop app generates an image and searches through the gateway. **Step 4: Commit** `docs: describe Codex features and gateway-connect`; then remove `docs/superpowers/` and `docs/implementation-status.md`, push, open the one PR.
