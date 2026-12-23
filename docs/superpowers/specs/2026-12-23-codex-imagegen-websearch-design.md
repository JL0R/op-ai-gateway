# Codex image generation and standalone web search through the gateway — design

Status: Phase 0 done, all open questions decided; awaiting approval of the document (2026-12-23). Branch `feat/codex-imagegen-websearch`.

## 1. Intent

A user who runs the Codex desktop app (or CLI) through the gateway with an
OpenAI subscription asks for an image and is told it is not possible. The
user wants Codex's built-in image generation and image editing to work
through the gateway, served by the OpenAI subscription where there is one and
by a local image model where the token says so. Turning image generation on
in Codex also turns on Codex's own web search tool; that search must work
too, not fail.

## 2. What is true today (verified)

All Codex facts below are from the openai/codex source at tag
`rust-v0.177.4` (the installed `codex-cli 0.177.4`) and from loopback-stub
runs of the real binary with an isolated `CODEX_HOME` (2026-12-23).

### 2.1 Codex side

- Image generation is a **client-side extension tool**
  `image_gen.imagegen` (`codex-rs/ext/image-generation`), not the Responses
  hosted `image_generation` tool.
- Codex offers it only if (`core/src/tools/spec_plan.rs`
  `image_generation_available`, and `ext/image-generation/src/extension.rs`):
  feature `image_generation` on (Stable, default on), plan not Free, provider
  capability `image_generation`, model `input_modalities` contains `image`,
  and the provider is OpenAI-authenticated: either
  `requires_openai_auth = true` with a ChatGPT login, **or** a non-empty
  `http_headers["x-openai-actor-authorization"]`
  (`model-provider-info/src/lib.rs` `uses_openai_actor_authorization`).
- gateway-connect writes `requires_openai_auth = false` and
  `experimental_bearer_token = <gateway token>` and no such header
  (`gateway-connect/internal/target/codex/gateway.go` `gatewayProvider`), so
  the tool is never offered. Stub run: without the header 7 tools, no
  `image_gen`; with the header `image_gen.imagegen` is offered.
- When the model calls it, Codex sends `POST <base_url>/images/generations`
  with the gateway bearer, headers `x-codex-image-turn-id`,
  `x-codex-turn-metadata`, `originator`, and the actor header, and body
  `{"prompt", "model":"gpt-image-2", "background":"opaque", "quality":"auto",
  "size":"auto"}` (GIF output adds `output_format:"gif"` + options). The
  model name is a constant (`ext/image-generation/src/tool.rs:70`).
- Edits: `POST <base_url>/images/edits` with a **JSON** body
  `{"images":[{"image_url":"data:…"}|{"file_id":…}], "prompt", "model",
  "background", "quality", "size", "n"?}` (`codex-api/src/images.rs`), up to
  5 images.
- Codex requires the response `{"created": u64, "data":[{"b64_json": …,
  "generation_id"?, "image_metadata"?}], "background"?, "quality"?,
  "size"?}`. It stores the image under `CODEX_HOME/generated_images/…` and
  returns it to the model as an `input_image` in the
  `function_call_output` (verified in the stub run).
- The same actor header also makes Codex's **standalone web search**
  extension available (`ext/web-search/src/extension.rs`). For a model with
  `use_responses_lite` (in the user's catalog: every gpt-6.x model,
  gpt-5.6-*, gpt-daybreak-*, codex-auto-review) Codex then exposes `web.run`
  instead of the hosted `web_search` tool (`spec_plan.rs`
  `standalone_web_search_enabled`). Stub run with `gpt-6.2-sol`: without the
  header no search tool at all; with it `web.run`. For a non-lite model
  (`gpt-5.5`) the hosted `web_search` tool stays, with and without the
  header.
- `web.run` sends `POST <base_url>/alpha/search`
  (`codex-api/src/endpoint/search.rs`) with `SearchRequest {id, model,
  reasoning?, input?, commands?{search_query[], literature_search_query[],
  image_query[], open[], click[], find[], screenshot[], finance[],
  weather[], sports[], time[], response_length?}, settings?, max_output_tokens?}`
  and expects `SearchResponse {output: string, encrypted_output?: string,
  results?: [opaque json]}` (`codex-api/src/search.rs`). The `model` field is
  the Codex chat model of the turn.

### 2.2 Gateway side

- An OpenAI subscription target speaks Responses only, to
  `https://chatgpt.com/backend-api/codex` (`routing/resolver.go`
  `vendorSubscriptionOpenAITarget`), with `APIFlavors = [openai]`.
- `/v1/images/generations` and `/v1/images/edits` reach a vendor account only
  for GitHub Copilot (`routing/resolver.go:1411`); an OpenAI subscription
  account is never asked. Its model rows come from
  `chatgpt.com/backend-api/codex/models` and contain no image model.
- `/v1/images/edits` accepts multipart only (`gateway/images_edit_handler.go`).
- `/v1/alpha/search` does not exist.
- Inbound client headers are not forwarded upstream by the native proxy
  (`provider/proxy.go` `sendNativeProxy` sets content type and the target's
  extra headers only), so the actor header never reaches OpenAI.
- Local images: the gateway relays `/v1/images/generations` to sd-server /
  sglang-omni and rewrites `model` to the mapping's provider model
  (`gateway/native_passthrough.go:779`). sd-server reads only `prompt`, `n`,
  `size` ("WxH"), `output_format`, `output_compression` and answers
  `{created, output_format, data:[{b64_json}]}`. A JSON→multipart edit body
  builder already exists for the portal chat (`gateway/chat_runs_images.go`
  `buildImageEditBody`).
- Hosted web search emulation exists for non-OpenAI targets: the token's
  `hosted_web_search_server_id` names a `builtin_web_search` instance with
  tools `web_search` and `web_fetch` (MCP Gateway §8, §10–§13, ADR-168).

### 2.3 Phase 0 capture (done 2026-12-23)

Real Codex 0.177.4 with the user's ChatGPT login (business plan) in an
isolated `CODEX_HOME`, `openai_base_url` pointed at a loopback recording
proxy that forwarded to `chatgpt.com`; model `gpt-6.2-sol`. One generation,
one edit, one search; all 200. Credentials were redacted in the capture.
Caveat: with a non-OpenAI base URL Codex omits its internal Responses
metadata; the image and search calls do not carry it anyway.

- **Responses WebSocket.** Codex first tries a WebSocket upgrade on
  `…/responses`; the proxy refused it (426) and Codex fell back to HTTP
  POST without a visible error (one `ERROR … failed to connect to
  Responses WebSocket` log line).
- **Generation.** `POST https://chatgpt.com/backend-api/codex/images/generations`.
  Request headers: `authorization: Bearer <ChatGPT access token>`,
  `chatgpt-account-id`, `content-type: application/json`, `originator`,
  `user-agent`, `version: 0.177.4`, `x-codex-image-turn-id`,
  `x-codex-turn-metadata`. No actor header, no `OpenAI-Beta`. Body exactly
  as in §2.1 (`prompt`, `background:"opaque"`, `model:"gpt-image-2"`,
  `quality:"auto"`, `size:"auto"`). Response (~2.4 MB, not streamed):
  `{created, background, model:"gpt-image-2-codex", output_format:"png",
  quality:"low", size:"1254x1254", safety_identifier:null,
  usage:{input_tokens, input_tokens_details{image_tokens,text_tokens},
  output_tokens, output_tokens_details{…}, total_tokens},
  data:[{b64_json, generation_id, encrypted_edit_state}]}`.
- **Edit.** `POST https://chatgpt.com/backend-api/codex/images/edits`,
  `content-type: application/json`, same headers; body `{images:[{image_url:
  "data:image/png;base64,…"}], prompt, background, model:"gpt-image-2",
  quality:"auto", size:"auto"}` — **1.2 MB for one 1254×1254 PNG**, so the
  gateway's edit body limit must allow at least 5 such images (Codex's
  maximum). Response has the same shape as generation; usage counts the
  input image tokens.
- **Response headers on both image calls** carry the Codex limit family:
  `x-codex-active-limit: imagegen_premium`, `x-codex-plan-type`,
  `x-codex-primary-*` / `x-codex-secondary-*` (all 0 here),
  `x-codex-credits-has-credits/-balance/-unlimited`,
  `x-codex-imagegen-request-id` (Codex reads it for error reports) and
  `x-oai-request-id`.
- **Search.** `POST https://chatgpt.com/backend-api/codex/alpha/search`.
  Headers: bearer, `chatgpt-account-id`, `content-type`, `originator`,
  `user-agent`, `version` — **no** `x-codex-*` headers. Body
  `{id, model:"gpt-6.2-sol", input:[<the user's message item, with an
  internal_chat_message_metadata_passthrough object>], commands:
  {search_query:[{q}], open:[{ref_id:"https://go.dev/dl/"}, …],
  response_length:"short"}, settings:{allowed_callers:["direct"],
  external_web_access:false}, max_output_tokens:10000}`. `open.ref_id` can
  be a plain URL. Response `{output, encrypted_output, results}`: `output`
  is text with page titles/URLs, `citeturn0search0`-style citation markers
  and `[wordlim: N]` hints; `results` are `{type:"text_result", domain,
  ref_id:"turn0searchN", title, url, snippet}`. No `x-codex-*` limit
  headers on the search response.
- **Header replay (2026-12-23).** Direct calls with only `Authorization`,
  `chatgpt-account-id`, `Content-Type`, a Go-style `User-Agent` and the
  gateway's static subscription headers (`originator: codex_cli_rs`,
  `OpenAI-Beta: responses=experimental`) succeed: search 200 (also without
  the two static headers), generation 200 with the same response shape and
  `x-codex-active-limit: imagegen_premium`. So the backend needs **none** of
  Codex's own headers (`version`, `x-codex-image-turn-id`,
  `x-codex-turn-metadata`). The edit endpoint was not replayed (it would
  cost another image); it is assumed to behave like generation and is
  checked by the first live test of Phase 1.
- **Still unknown:** error and quota-exhausted response shapes (none
  occurred); what sd-server does with `size:"auto"`.

## 3. Goals

1. Codex (desktop and CLI) can generate and edit images through the gateway.
2. A token with an OpenAI subscription account serves `gpt-image-2` from the
   subscription.
3. A token can instead send Codex's image requests to a local image model,
   or switch them off.
4. Codex's standalone web search (`web.run` → `/v1/alpha/search`) works
   through the gateway: by default the OpenAI subscription searches for an
   OpenAI subscription model and the gateway searches for every other model;
   the behaviour is selectable per token.
5. gateway-connect sets the actor header for Codex only when the gateway will
   serve it.

## 4. Non-goals

- The Responses hosted `image_generation` tool (Approach B, rejected).
- Image generation for other clients beyond what falls out of serving
  `/v1/images/*` for `gpt-image-2` (any client may call it; no client-specific
  work).
- Full `web.run` command coverage on the gateway path: `finance`,
  `weather`, `sports`, `screenshot`, `image_query`,
  `literature_search_query` are answered with a short "not supported here"
  text on the gateway path (they pass through unchanged on the vendor path).
- Codex web search for lite models without image generation (the header is
  one switch for both; decided in §8).
- Fixing sd-server's edit limitations (strength 0.75, luminance masks, first
  edit image defect); they apply unchanged to the local path.

## 5. Anti-goals

- The actor header or any client credential reaching OpenAI or any upstream.
- A local SD model appearing under an OpenAI name in model listings.
- `gpt-image-2` entering Codex's chat model catalog via gateway-connect.
- Any change in behaviour for requests and tokens that do not use the new
  settings (images for other models, Copilot images, hosted web search loop).

## 6. Approaches

### Images

- **A — Passthrough to the ChatGPT images endpoints (chosen).** The OpenAI
  subscription account gets a fixed image row `gpt-image-2`; generations and
  JSON edits are relayed to `…/backend-api/codex/images/{generations,edits}`
  with the subscription bearer and account headers. Minimal transformation,
  same route Codex itself uses with a ChatGPT login.
- **B — Translate to a Responses call with the hosted `image_generation`
  tool.** Reuses the known Responses route, but needs a two-way translation
  and is equally unverified on the subscription backend. Rejected.

### Choosing a local image model

- **Token setting (chosen).** A per-token "Codex images" setting decides
  where `gpt-image-2` goes.
- **A mapping named `gpt-image-2`.** No new setting, but a local model under
  an OpenAI name in every listing, and the winner against the subscription
  row is decided by routing order instead of an explicit choice. Rejected.

### Web search (`/v1/alpha/search`)

- **S1 — gateway searches** with the token's web search instance
  (`web_search` / `web_fetch`).
- **S2 — vendor searches**: passthrough to the subscription's
  `…/alpha/search`.
- **S3 — by model (chosen default):** resolve the request's `model` for the
  token; an OpenAI subscription target → S2, any other → S1. Mirrors ADR-168
  ("with an OpenAI target the vendor searches"). Per token the user can pick
  S1, S2, S3 or off.

## 7. Design

### 7.1 Phase 0 — live capture (spike, throwaway)

Run the real Codex 0.177.4 in an isolated `CODEX_HOME` with the user's own
ChatGPT login (the user logs in; the agent enters no credentials), its
ChatGPT base URL pointed at a loopback recording proxy that forwards to
`chatgpt.com`. Trigger one generation, one edit and one `web.run` search
with a lite model. Record method, path, request headers (credentials
redacted), body, status, response headers and body (images truncated). The
capture is the contract for Phases 1 and 3; it is summarised (not stored
raw) in the architecture docs. If an endpoint differs from §2.3's
assumption, the design is revised before Phase 1.

**Result (2026-12-23):** the assumed endpoints are right (§2.3); no design
change is needed. Consequences folded into Phases 1 and 3:

- **No client header is forwarded** on image or search calls: the header
  replay shows the backend needs none. The gateway sends its existing
  subscription headers only. U2's allowlist stays the approved fallback if
  a later backend change starts requiring them.
- The image usage row is unit image, quantity = images returned, **no token
  counts** (ADR-041(b) billing XOR; same as Copilot images). The backend's
  `usage` object is not recorded (implementation ruling 2026-12-23).
- The `x-codex-*` limit headers of image responses reach the client the
  same way as on subscription Responses passthrough
  (`gateway/ratelimit_headers.go`); the `imagegen_premium` family name is
  kept as sent.
- The JSON edit body limit admits at least 5 images of ~1.2 MB each.
- `encrypted_edit_state` and `generation_id` are passed through untouched.
- S1's `results` use Codex's shape `{type:"text_result", domain, ref_id,
  title, url, snippet}`; on the gateway path `ref_id` is the result URL
  itself, so a later `open` (which Codex sends with a plain URL or a
  ref id) needs no server-side state (author's call).

### 7.2 Phase 1 — images on the OpenAI subscription

- **Model row.** Every OpenAI subscription account serves one synthetic
  image row `gpt-image-2` (capabilities `image`, `image_edit`; flavor
  `openai_images`), not stored with the discovered rows, so rediscovery does
  not drop it.
- **Listings (user request 2026-12-23).** The row appears wherever a GitHub
  Copilot image row appears today: the vendor account's model list in the
  portal, the model offering / `/v1/models` listings and the portal chat's
  image model choice, under the account's prefix rules. The mechanism is the
  one Copilot uses: `routing.IsVendorImageModel` (today Copilot-only,
  `routing/vendor_copilot.go:109`) also answers true for this row, so
  `portal/service_vendor_listing.go:347` and the model offering list it
  without a second code path. This listing is independent of the Phase 2
  token setting, which only decides where the bare name `gpt-image-2` goes
  for a token.
- **Routing.** The vendor images guard (`resolver.go:1411`) admits an OpenAI
  subscription account for `openai_images` requests on that row. A new target
  builder (sibling of `copilotImageTarget`) sets Endpoint
  `https://chatgpt.com/backend-api/codex`, `Subscription = true`, the static
  Codex headers, `APIFlavors = [openai_images]`; the images path for a
  subscription target is `/images/generations` / `/images/edits` (no `/v1`),
  analogous to `/responses` in `storedEndpointModeFor`.
- **Edits.** `/v1/images/edits` additionally accepts
  `Content-Type: application/json` (Codex's body). For a subscription target
  the JSON body is relayed unchanged (model rewritten). Multipart edits to a
  subscription target are converted to Codex's JSON shape (data URLs) or
  refused — builder's call after Phase 0 shows what the backend accepts.
- **Auth** is the existing subscription path (`subscriptionAuthCtx`: bearer,
  `chatgpt-account-id`, refresh). **Forwarded client headers:** none (§7.1 result). U2 (decided by the user
  2026-12-23) allows the fixed allowlist `x-codex-image-turn-id` and
  `x-codex-turn-metadata` only if the backend starts requiring them; never
  `Authorization`, `x-openai-actor-authorization`, cookies or other client
  headers.
- **Usage.** One usage row per call, billing unit images, attributed to the
  vendor account like subscription text calls; quota/limit refusals from the
  backend are surfaced in the gateway's normal error shape.

### 7.3 Phase 2 — token setting "Codex images" and the local path

- **Setting** on user and service tokens: `codex_image_target` with values
  `auto` (default), `mapping:<id>` (a local image mapping the token may use)
  and `off`. Stored like the other token settings (migration, DTO, token
  dialog, validation on save that the mapping is an image mapping the
  principal can use). Decided by the user 2026-12-23 (U1).
- **Effect** on a request for the literal model `gpt-image-2` from this
  token:
  - `auto`: ordinary name resolution, exactly as today. A row named
    `gpt-image-2` (the Phase 1 subscription row without prefix, a Copilot
    row of that name) serves it; with none, the normal no-route error.
    Existing Copilot users see no change.
  - `mapping:<id>`: the setting wins over any row of that name; the request
    goes to that mapping.
  - `off`: the setting wins; the request gets the normal no-route error,
    even if a row of that name exists.
  Other model names, and prefixed names such as `<prefix>gpt-image-2`, are
  never affected. Whether a bare `gpt-image-2` that the setting resolves to a
  local mapping also appears in `/v1/models` is the builder's call; it must
  not be shown as an OpenAI model in the portal (anti-goal §5).
- **Local adaptation** (only for a non-subscription target reached through
  this setting): drop `size` when it is `"auto"` (unless Phase 0/a probe
  shows sd-server accepts it), drop `background` and `quality`; for edits,
  convert Codex's JSON (data URLs; `file_id` refused with a clear error) to
  multipart via the existing builder. The existing per-mapping
  `image_edit_drop_first` applies.

### 7.4 Phase 3 — `/v1/alpha/search`

- **Endpoint** `POST /v1/alpha/search`, gateway-token authenticated, same
  RBAC and rate limiting as the other inference endpoints.
- **Token setting** `codex_search_mode`: `auto` (S3, default), `gateway`
  (S1), `vendor` (S2) and `off`.
- **Routing for S3.** Resolve `model` for the token as a Responses request
  would; an OpenAI subscription target → S2, any other → S1. `vendor` with
  no subscription target for the model → S1 (§8).
- **S2** relays the body unchanged to the subscription's `…/alpha/search`
  (Phase 0 shape), with subscription auth; usage row per call.
- **S1** uses the token's hosted web search instance
  (`hosted_web_search_server_id`); with none in force, the answer is a 200
  with an `output` text saying web search is not set up for this token
  (Codex shows it to the model; no 4xx that Codex retries). Mapping:
  `search_query[]` → `web_search` per query (`q`, `recency` → freshness,
  `domains` → domain filter); `open[]` with a URL or a `ref_id` from an
  earlier result in the same response → `web_fetch`; `find` on a fetched page
  → substring search in the fetched text; everything else → "not supported
  here". `output` is a plain-text rendering with numbered results and
  `ref_id`s (`turnXsearchY` style is not required; any stable id the gateway
  can resolve again within the request); `results` carries
  `{title,url,snippet}` objects; no `encrypted_output`. Calls are recorded
  like the hosted search loop's MCP calls.

### 7.5 Phase 4 — gateway-connect

- gateway-connect asks the gateway whether this token gets Codex image
  generation (a field on an existing token/identity endpoint, or a small
  `GET /v1/codex/features` returning `{image_generation, web_search}` —
  builder's call) and sets `http_headers["x-openai-actor-authorization"]`
  when image generation is available, removes it when not. The value is a
  fixed non-secret marker (`"op-ai-gateway"`).
- `gpt-image-2` must not enter the Codex model catalog gateway-connect
  writes (filter image-only rows if the listing contains them).
- An origin change already drops `http_headers`; the header is re-set
  afterwards by the same rule.

### 7.6 Documentation

Architecture docs updated in the same branch: compatibility-and-inference
(images edits JSON, alpha/search), external-vendor-accounts (subscription
image row, endpoints from Phase 0), mcp-gateway (S1 search mapping),
security-auth-rbac (token settings), api-surface, data-model (migrations),
gateway-connect README, and a new ADR (next free number at merge time;
ADR-179 is the highest on main 2026-12-23).

## 8. Calls made after the builder check (author's calls, correctable)

- **Several subscription accounts or a vendor group.** `gpt-image-2` on the
  subscription routes exactly like a text model name: routing order, vendor
  account groups, failover and limit cooldowns apply unchanged. No account id
  in the token setting.
- **gateway-connect timing and "available".** gateway-connect writes the
  Codex config only on `setup` and `switch` (it has no launch flow;
  `appserver.go` only validates config). The header is decided on `setup`;
  a changed token setting takes effect on the next `setup`. "Image
  generation available" means a request for `gpt-image-2` from this token
  would resolve to some target (subscription, Copilot or local), answered by
  the new `GET /v1/codex/features` (there is no token identity endpoint to
  extend).
- **Header only with images.** No header when image generation is not
  available, even if search would be (former Q1). Lite models then keep
  today's behaviour (no search tool).
- **Search `off`.** `/v1/alpha/search` answers 200 with an `output` text
  saying web search is switched off for this token, never a 4xx (Codex
  would retry or surface a transport error).
- **`vendor` mode without a subscription target** falls back to the gateway
  search (former Q2).
- **OpenAI api-key and Copilot targets get S1.** S2 exists only for the
  ChatGPT subscription backend; Phase 0 cannot verify an `/alpha/search` on
  api.openai.com. This narrows ADR-168's "vendor searches for an OpenAI
  target"; the new ADR states it.

## 9. Open questions for the user

- **U1 (decided).** `auto` is ordinary name resolution; `mapping:<id>` and
  `off` override a row of that name. See §7.3.
- **U2 (decided).** Allowlist `x-codex-image-turn-id`,
  `x-codex-turn-metadata` if Phase 0 shows the need. See §7.2.

## 10. Left to the builder

Exact names of settings, migrations and DTO fields; the features endpoint
shape; how the synthetic row is injected; the `output` text format of S1;
test layout. Each phase ships with tests (TDD) and its docs; all phases go
into one PR (user decision 2026-12-23), built in the order 1 → 2 → 3 → 4.
