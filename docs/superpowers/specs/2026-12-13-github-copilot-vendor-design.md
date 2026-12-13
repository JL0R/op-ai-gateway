# GitHub Copilot as a subscription vendor — design

Status: for approval · Branch: `feat/github-copilot-vendor` · Date: 2026-12-13

## 1. Intent

The owner of a GitHub Copilot plan (Pro, Pro+, Business or Enterprise) connects it
to the gateway as a personal vendor account ("Anbieter") and spends that plan's
allowance through the gateway, with the clients already wired to it: **Claude Code**
and **Codex** (via `gateway-connect`). The immediate user is the operator
themselves, on their own Business seat.

A second, separate project follows: making the **GitHub Copilot CLI** a gateway
client (inbound, via its BYOK `COPILOT_PROVIDER_*` variables and a third
`gateway-connect` target). It is out of scope here, but it is why this design
already carries the decision and image models: Copilot clients are expected to
need them next.

The work extends the existing experimental, ToS-restricted subscription path
(`docs/architecture/cross-cutting/external-vendor-accounts.md`, ADR-049) with a
third subscription vendor. It is not a supported, multi-tenant capability, and
must never be presented as one.

## 2. Goals, non-goals, anti-goals

**Goals**

- A `github_copilot` vendor account, subscription auth only, connected by GitHub's
  device flow or by a token import.
- Every Copilot model reachable over the wire that model natively speaks, so
  Claude Code against a Claude model and Codex against a GPT model are relayed
  **losslessly** (thinking, cache control, encrypted reasoning, tools), and any
  other client/model pairing is translated.
- The Copilot decision models (`/v1/decisions`, `/v1/systemone`) and the image
  model (`/v1/images/generations`, `/v1/images/edits`) are served too.
- The plan's allowance (premium requests, overage, reset date) and per-request
  cost show up in the account's usage card, and drive the existing limit and
  vendor-group logic.

**Non-goals (this project)**

- The Copilot CLI (or VS Code, JetBrains, ...) as an inbound client.
- Embeddings: the gateway serves no embeddings endpoint, so Copilot's embedding
  models are not listed.
- The WebSocket Responses transport (`ws:/responses`) Copilot advertises: HTTP
  `/responses` is what the gateway already relays.
- Copilot code completions (the inline-completion product).
- An `api_key` auth type: GitHub offers no API key for the Copilot backend.

**Anti-goals (a failure even if it works)**

- **Sharing a Copilot seat.** Seats are licensed per person; a Copilot account
  must never be usable by anyone but its owner.
- **Gaming billing.** The gateway must never set `X-Initiator` (or any other
  header) to make a request look cheaper than it is.
- **Leaking a credential.** Neither the long-lived GitHub token nor the Copilot
  bearer may reach a client, a log, a payload capture, the portal DTO, or any host
  other than GitHub's own.
- **Presenting it as supported.** UI and docs keep the experimental / ToS warning
  the other subscriptions carry.

## 3. Constraints

- **Terms.** Using a Copilot subscription outside GitHub-endorsed clients is not
  endorsed (GitHub names OpenCode, Zed and its own SDK as supported third-party
  clients). The token exchange and the API are undocumented; the client identity
  is borrowed. Same posture as the OpenAI and Anthropic subscription paths:
  behind `vendor_accounts_enabled` and `vendor_subscriptions_enabled`, every
  reverse-engineered value marked **VERIFY-LIVE** and confined to
  `internal/vendorauth/constants.go` (and the resolver's dispatch literals, since
  `routing` cannot import `vendorauth`).
- **Client identity.** Only the VS Code Copilot client id
  (`Iv1.b507a08c87ecfe98`) is known to be accepted by the token exchange; projects
  that registered their own GitHub App were refused at
  `copilot_internal/v2/token`. So the gateway borrows that id. It must be
  overridable (the existing `Endpoints` override pattern) so an operator can
  correct it without a release.
- **Business/Enterprise hosts differ.** The API host comes from the token
  exchange (`endpoints.api`); it must not be hard-coded.
- **github.com only.** Device flow, exchange and quota go to `github.com` /
  `api.github.com`. GitHub Enterprise Cloud with data residency (GHE.com tenants)
  and GitHub Enterprise Server are out of scope; the portal says "Enterprise on
  github.com". The host allowlist (§6.2) matches that.
- **Architecture rules** of `vendorauth` stay: it may import `capture`, nothing
  from `provider`, `portal` or `routing`.

## 4. What the spike established (live, 2026-12-13, one Business seat)

A throwaway script (outside the repo, tokens deleted afterwards) ran the whole
chain once. These are observations from one account on one day, not a contract;
all of it is VERIFY-LIVE.

- **Device flow** (`POST https://github.com/login/device/code`, poll
  `POST https://github.com/login/oauth/access_token` with
  `grant_type=urn:ietf:params:oauth:grant-type:device_code`), client id above,
  `scope=read:user`: worked. The answer carried `token_type: bearer`, an empty
  `scope`, **no `refresh_token` and no `expires_in`**.
- **Token exchange** `GET https://api.github.com/copilot_internal/v2/token` with
  `Authorization: token <github token>` plus editor headers: `200`, a Copilot
  bearer valid **86 400 s** (`expires_at`, `refresh_in` = 86 340), and
  `endpoints.api = https://api.business.githubcopilot.com` (plus `exp`, `proxy`,
  `telemetry`, `origin-tracker` hosts), `sku = copilot_for_business_seat_quota`.
- **Quota** `GET https://api.github.com/copilot_internal/user` (GitHub token):
  `copilot_plan = business`, `token_based_billing = true`,
  `quota_snapshots.premium_interactions = {entitlement 1900, remaining 1900,
  percent_remaining 100, overage_permitted true, overage_count 0,
  unlimited false}`, `chat` and `completions` `unlimited: true`,
  `quota_reset_date = 2027-01-01`. Also `cli_enabled: false` (org policy; relevant
  to the follow-up project only).
- **What the quota counts.** Since 2026-06-01 every Copilot plan bills in GitHub
  AI Credits (1 credit = USD 0.01; Business includes USD 19 = 1900 credits per
  seat per month, pooled at the billing entity). The `premium_interactions`
  entitlement of 1900 is therefore a **credit balance**, not a request count,
  despite its name. The per-request `copilot_usage` prices confirm 1 AIU = 1
  credit: `gpt-5.3-codex` was priced at 175 AIU per 1 M input tokens and 1400 AIU
  per 1 M output tokens, i.e. USD 1.75 / USD 14 per million, the vendor's list
  price. So `total_nano_aiu / 1e9 × 0.01` is the request's cost in USD.
  Not observed: whether `remaining` falls per request or with a delay (the
  quota was read once, before the probes).
- **Models** `GET {api}/models` (Copilot bearer): each model carries
  `supported_endpoints`, `capabilities.type` (`chat` | `decisions` | `image` |
  `embeddings`), `capabilities.limits` (context, output, vision), `supports`
  (tool calls, streaming, `reasoning_effort` list, adaptive thinking),
  `model_picker_enabled`, `policy.state`, `vendor`, `name`:

  | Models (examples) | `supported_endpoints` |
  |---|---|
  | `claude-haiku-5.5`, `claude-sonnet-5.5`, `claude-opus-5.5`, `claude-haiku-4.5` | `/v1/messages`, `/chat/completions` |
  | `gpt-5.3-codex`, `gpt-6-luna`, `gpt-6.1-sol`, `mai-code-2`, ... | `/responses`, `ws:/responses` |
  | `gemini-3.8-flash`, `gemini-4-*` | `/chat/completions` |
  | `gpt-6-luna-decisions` (type `decisions`) | `/v1/decisions` |
  | `microsoft-decision-1-1` (type `decisions`) | `/v1/systemone` |
  | `gpt-image-2.5-flare` (type `image`) | `/v1/images/generations`, `/v1/images/edits` |
  | legacy `gpt-4o*`, `gpt-4.1`, `gpt-3.5-turbo`, embeddings | *(absent)* |

  Each model also carried `warning_message: "Your billing plan has changed to
  usage-based billing ... update your client"` — the borrowed editor version was
  too old.
- **Wire probes**, all `200`: `/chat/completions` (Claude, Gemini),
  `/v1/messages` (Claude) non-streaming and **streaming with a Claude-Code-shaped
  body** (adaptive thinking, `anthropic-beta`, `cache_control`, tools), and
  `/responses` **streaming with a Codex-shaped body** (`store:false`,
  `include:[reasoning.encrypted_content]`, `reasoning`, tools). Decision and image
  endpoints were **not** probed.
- **Deviations from the vendors' own wire:**
  - No rate-limit response headers. Cost arrives in the body as
    `copilot_usage = {token_details: [{model, token_type (input | cache_read |
    cache_write | output), token_count, batch_size, cost_per_batch}],
    total_nano_aiu}` — a top-level field on non-streaming answers, and an
    **extra SSE `data:` event** on streams (Messages and Responses).
  - The Messages stream ends with **`data: [DONE]`**, which Anthropic never sends.
  - Response headers include `x-copilot-*` and `x-github-*` diagnostics.

## 5. Approaches

**A — per-model native wire (chosen).** Discovery stores each model's
`supported_endpoints`; the resolver builds the target per model row: a request
in the model's own dialect is relayed (passthrough), any other is translated to
the model's native wire. Reuses the Anthropic Messages client, the Responses
client and the OpenAI-compatible client, pointed at the Copilot host with the
Copilot bearer and headers. Lossless for the two main clients; the cost is that a
single account now serves different dialects per model, which the served-flavor
logic (§4 of the vendor chapter) has so far decided per account.

**B — translate everything.** Every request through the neutral model to the
target model's wire. One path, one place for headers and sanitizing, but lossy
exactly where Claude Code and Codex depend on the wire (thinking blocks and
signatures, prompt caching, encrypted reasoning replay); a regression against the
existing subscriptions. Rejected.

**C — a community proxy (`copilot-api`) behind the Custom vendor.** No gateway
code, but the Custom vendor speaks only `chat/completions`, which Copilot's GPT
models do not serve, so Codex would be unusable; plus a foreign process holding
the token and no usage integration. Rejected.

## 6. Design

### 6.1 The vendor

- New vendor id `github_copilot` (`routing.VendorGitHubCopilot`), portal label
  "GitHub Copilot". Not a preset vendor (no stored `base_url`; the host comes from
  the token exchange) and not OpenAI-compatible in the `IsOpenAICompatibleVendor`
  sense.
- `auth_type = subscription` only; creating one with `api_key` is refused with the
  existing `400 vendor_account.auth_type_invalid`.
- **Never shared.** Every raise of `share_level` above `none` is refused for this
  vendor, regardless of `vendor_subscription_sharing_enabled`, with a dedicated
  error code (builder's naming, e.g. `409 vendor_account.not_shareable`). The
  resolver's grant must also never offer a Copilot account to anyone but its owner,
  even if a share level or link were written by other means (defence in depth:
  treat its effective level as `none`). Owner-only usage sharing
  (`share_usage_with_members`) is moot and may stay as is.
- Static model seed: **empty**, like the preset vendors. Discovery is the only
  source.
- Vendor account groups (§12) are personal and same-vendor; nothing special is
  needed for Copilot, and nothing is blocked.

### 6.2 Credential and token set

The sealed `oauth_tokens` set of a Copilot account holds (field names are the
builder's):

- the **GitHub token** (long-lived, the thing that is connected and validated);
- the **Copilot bearer** and its `expires_at` / `refresh_in`;
- the **API host** from `endpoints.api`;
- best-effort identity for display: plan / sku.

There is no OAuth `refresh_token`. "Refresh" means **re-running the exchange**
with the GitHub token. The design must not pretend otherwise in the shared code:
the vendor-aware switch in `resolveSubscriptionBearer` gets a Copilot branch that
re-exchanges, under the existing per-account lock (`lockVendorAccount`) and the
narrow writer (`SetVendorAccountOAuthTokens`), when the Copilot bearer is within
the refresh buffer of its expiry (or past `refresh_in`). The exchange result also
refreshes the stored API host.

Status transitions mirror §3.4: an exchange answered `401`/`403` (GitHub token
revoked, seat removed) flips the account to `needs_reconnect`; a transient error
(network, `5xx`, `429`) leaves it and proceeds fail-open without a bearer, as the
other vendors do.

**API host allowlist.** The stored host is used only if it is `https`, has no
userinfo/path/query, and its host is `api.githubcopilot.com` or a subdomain
`api.<plan>.githubcopilot.com`. Anything else fails closed (no request, no
bearer sent). This prevents a tampered or unexpected exchange answer from
redirecting the bearer.

### 6.3 Connect

Gated like every subscription connect (credential gate, module flag, then
`vendor_subscriptions_enabled`), endpoints under
`POST /api/portal/vendor-accounts/{id}/connect/*`.

- **Device flow (primary).** GitHub's standard RFC 8628 flow, reusing the
  existing `connect/device/begin` and `connect/device/poll` endpoints and their
  pending-state handling (begin returns `{user_code, verification_url}`, poll
  answers `{connected}`; `authorization_pending` and `slow_down` keep polling,
  `expired_token` / `access_denied` end it). On success the GitHub token is
  validated (below) and sealed.
- **Token import (quick start).** The user pastes a GitHub OAuth token already
  issued to the borrowed client id. No refresh token, no expiry. Builder: whether
  the portal also offers a file-assisted import (Copilot editors keep the token in
  `~/.config/github-copilot/apps.json`, keyed by `github.com:<client id>`;
  VERIFY-LIVE) follows the existing in-browser, data-minimizing pattern of §3.1 if
  done at all.
- **No authorization-code paste flow.** GitHub's device flow covers remote
  gateways already.

**Validation (§3.5).** The probe is the token exchange itself: one call that
names no model. `200` with a token = valid; `401` = rejected
(`connect_invalid_credentials`); `403`/`404` most likely "no Copilot seat"
(VERIFY-LIVE) and must surface as its own, understandable error, not as a bad
token; network/`5xx` = inconclusive, import allowed through, as today.

After a successful connect: status `active`, then best-effort model discovery
(§6.5), as for the other vendors.

### 6.4 Request headers

Every request to the Copilot API carries, besides `Authorization: Bearer
<copilot bearer>`:

| Header | Value | Notes |
|---|---|---|
| `Editor-Version` | `vscode/<version>` | **configurable**, see below |
| `Editor-Plugin-Version` | `copilot-chat/<version>` | configurable with it |
| `Copilot-Integration-Id` | `vscode-chat` | |
| `User-Agent` | `GitHubCopilotChat/<version>` | |
| `Openai-Intent` | `conversation-panel` | |
| `X-Initiator` | `user` or `agent` | rule below |
| `X-Request-Id` | fresh UUID per request | |

All VERIFY-LIVE constants in `vendorauth/constants.go` (resolver literals
mirrored with the usual comment). The exchange and quota calls to
`api.github.com` send `Authorization: token <github token>` plus the editor
headers.

**Editor version knob.** The spike's old version drew a "please update your
client" warning. The two version strings are a system setting (or a per-account
field — builder's choice; precedent: the Codex `client_version` knob, §6.6)
with a current default, so they can be raised without a release.

**`X-Initiator` rule (honest).** `agent` when the request's last user-role turn
contains **any** tool result (Messages `tool_result` block, Responses
`function_call_output` / `custom_tool_call_output` item, chat-completions `tool`
message after the last user message), regardless of injected text beside it
(Claude Code puts system reminders next to tool results; Codex may append
context items after a tool output). `user` otherwise. Decided per request from
the inbound body on both passthrough and translate paths, never configurable.
Under token-based billing the header is not expected to change the price (the
cost is the tokens); it is set so the request describes itself truthfully, and a
wrong reading costs nothing extra. VERIFY-LIVE whether GitHub still meters
anything by it.

### 6.5 Model discovery and catalog

`GET {api}/models` with the Copilot bearer, at connect and on the account's
model refresh, through the existing discovery plumbing (fail-soft, bounded,
§6.3/§6.4 of the vendor chapter). A model is kept when:

- `capabilities.type` is `chat`, `decisions` or `image`, **and**
- `supported_endpoints` names at least one wire the gateway can serve
  (`/v1/messages`, `/responses`, `/chat/completions`, `/v1/decisions`,
  `/v1/systemone`, `/v1/images/generations`, `/v1/images/edits`), **and**
- `policy.state` is not a refusal (`enabled` or absent kept; anything else
  dropped — VERIFY-LIVE, the spike saw only `enabled` and absent).

Dropped: embeddings, and the legacy models without `supported_endpoints`
(their wire is unknown; my call, revisit if a client needs `gpt-4.1`).
`model_picker_enabled` does not filter (Copilot hides some usable models from its
own picker, e.g. `claude-opus-5`).

Each catalog row additionally stores the model's **supported endpoints** (new
column or structured field on `vendor_account_models`; migration — builder's
shape). Only Copilot rows use it; for every other vendor it stays empty and
nothing changes. `display_name` comes from `name`. The row's model type
(chat / decisions / image) is derivable from the endpoints and need not be a
separate column unless the builder prefers it.

`model_prefix` and per-token prefixes work unchanged (§6.5, §11).

### 6.6 Serving: per-model target

`vendorAccountModelTarget` gets a `VendorGitHubCopilot` branch that builds the
target from the **row's** endpoints and the inbound fine flavor. All Copilot
targets: `Subscription = true` (bearer resolved at dispatch), no `APIToken`,
`VendorAccountID` set, Copilot `ExtraHeaders` (the static ones; `X-Initiator` and
`X-Request-Id` are per request and added at dispatch), and the **endpoint is the
account's stored API host, resolved at dispatch** (the resolver does not open the
token set). No masquerade.

| Row serves | Inbound | Route |
|---|---|---|
| `/v1/messages` | `anthropic_messages` | **passthrough** to `{api}/v1/messages` (Anthropic client's native relay; client's `anthropic-beta` forwarded; no Claude-Code block) |
| `/v1/messages` | chat completions, Responses | **translate** to Messages (Anthropic client) |
| `/responses` | `openai_responses` | **passthrough** to `{api}/responses` (bare path, like the ChatGPT target) |
| `/responses` | chat completions, `anthropic_messages` | **translate** to Responses (Responses client) |
| `/chat/completions` only | any chat dialect | **translate** to `{api}/chat/completions` (OpenAI-compatible client; **no `/v1` prefix**) |
| `/v1/decisions` | `POST /v1/decisions` | **passthrough** (the ADR-100 decision route) |
| `/v1/decisions` | `POST /v1/systemone` | **translate** System One → OpenAI Decisions (ADR-100's existing translator) |
| `/v1/systemone` | `POST /v1/systemone` | **passthrough** (value-for-value relay, ADR-097) |
| `/v1/systemone` | `POST /v1/decisions` | **translate** OpenAI Decisions → System One (ADR-098's translator) if it applies to a vendor target; otherwise not served — builder verifies |
| `/v1/images/generations`, `/v1/images/edits` | images endpoints | **passthrough** relay |

Consequences the builder must carry through:

- **Served-flavor parity.** A Copilot account's served flavors are per model, so
  the resolver's flavor guard (`vendorAccountUsable`) and the listing overlay
  (§6.7, `ownVendorAccountModels`, `/v1/models`, `/v1/systemone/models`, portal
  `/api/portal/models` flags `image`, `image_edit`, `decision`,
  `decision_openai`) must read the same per-row rule. One shared predicate, as the
  existing code does for decisions.
- **Decision models are no longer only an allowlist.** `IsVendorDecisionModel`
  today means "OpenAI api-key account and upstream in `openAIDecisionModels`". A
  Copilot row is a decision model when its endpoints say so. The decision request
  path (`isVendorDecisionRequest`, `[any_decision]`) admits Copilot accounts.
- **Images on the vendor path.** `vendorAccountRoutingEligible` excludes the
  images flavor and every capability-gated request today. It must admit an images
  request (`image` / `image_edit` capability) for a Copilot image row, and only
  that. Other vendors stay excluded. Multipart edits must be relayed intact.
- **Cross-dialect translation into Responses.** Today an OpenAI subscription
  account refuses the `anthropic` dialect. A Copilot `/responses` row must accept
  it (Claude Code → GPT) by translating to Responses; the builder confirms the
  neutral → Responses client handles a request that originated as Messages
  (tools, images, reasoning effort).
- **Provider-switch sanitizing** (ADR-105) applies to the Copilot passthroughs as
  it does to the other vendors.
- `endpointModeFor`: the Copilot `/responses` path is bare like the ChatGPT one;
  Messages is `/v1/messages`; chat completions has no `/v1`.

**Delivery order.** Decisions and images are part of this project but come as
the **last phase**, after chat serving is live-verified: neither endpoint was
probed in the spike, and images on the vendor path touch the routing gate, the
cost gate (§5.7 assumes images never reach a vendor target) and the non-token
`billing_unit` usage rows. If their live check fails, they are cut from the
delivery and filed as a follow-up; the chat phases do not wait for them.

### 6.7 Response hygiene

On every Copilot answer, passthrough and translate:

- **Extract** `copilot_usage` (top-level field or the extra SSE event) for usage
  recording (§6.8), then **remove** it from what the client receives: drop the
  field from JSON bodies; drop an SSE event whose payload is only
  `copilot_usage`.
- **Drop `data: [DONE]`** from a Messages-wire stream (Anthropic clients do not
  expect it). Leave it on chat-completions streams, where it is standard.
- **Response headers:** only the existing passthrough allowlist reaches the
  client; `x-copilot-*` / `x-github-*` do not.
- Non-2xx answers keep the status → sentinel mapping and the bounded error
  snippet the Responses client already carries.

Whether Claude Code and Codex would tolerate the extras untouched is unverified;
the hygiene is required regardless, because the usage figures must not leak to
callers not entitled to them.

### 6.8 Usage, cost and limits

- **Per request: the real cost is stored.** The usage event's token counts come
  from the wire's own usage (as today); `copilot_usage.token_details` adds
  cache-read/cache-write counts where the wire lacks them. `total_nano_aiu` is
  converted to USD (§4) and **stored on the usage event** (new column). This
  deliberately amends ADR-126 / §5.6 ("vendor cost is read-time, never stored"):
  for Copilot the vendor states the price per request, so there is nothing to
  estimate. For a Copilot account this stored figure **is** its `vendor_cost`
  everywhere §5.6 reads one (cost column, cost report, dashboard), replacing the
  price-table API-equivalent and the learned subscription share; other vendors
  are unchanged. A Copilot answer without `copilot_usage` falls back to the
  price-table estimate, as today.
- **Limits work unchanged on top.** Because the figure is USD, the §5.7 cost
  limits (per user, total, EUR/USD) apply to Copilot accounts as to any other.
- **Active pull.** `copilot_internal/user` with the GitHub token, through the
  existing usage-refresh endpoint and lazy TTL (§5.2, §5.5). Snapshot: credit
  entitlement, remaining, percent remaining, overage permitted, overage count,
  unlimited flags, reset date, plan.
- **Included allowance and overage: a per-account setting** (operator's
  decision). A Copilot account carries an owner-set switch "allow overage"
  (stored on the account; migration with the other columns), **default off**
  (my call: spending beyond the included credits is billed to the plan owner,
  for a Business seat the employer, so it must be a deliberate choice).
  - **Off:** when the credit snapshot shows `remaining <= 0`, the account is
    blocked until `quota_reset_date` (a new or reused block reason beside the
    §5.7 / §12 ones; the resolver skips it like any blocked account, a vendor
    group moves to its next member). The block is lifted by the next snapshot
    showing credits again or by the reset date passing. A Copilot answer that
    reports the allowance exhausted (shape VERIFY-LIVE) also sets it.
  - **On:** the account keeps serving while GitHub permits overage
    (`overage_permitted`); the usage card shows the overage amount. A cap, if
    wanted, is an ordinary §5.7 cost limit in USD.
  - If GitHub reports `overage_permitted: false`, the switch has no effect and
    the account blocks at zero either way. The portal shows the switch disabled
    with that reason.
  - Editing the switch is an owner operation (the account is never shared).
  Vendor-group failover (§12.4) treats a Copilot `429` (and a quota-exhausted
  answer, shape VERIFY-LIVE) as a limit error. The group `credits` threshold
  reads the credit snapshot's percent used.
- **Usage card.** AI credits used / included (and in USD), reset date, overage
  state and amount, cost consumed through the gateway in the window.

### 6.9 Portal

- Vendor choice "GitHub Copilot" in the create form; auth type fixed to
  subscription; the sharing controls are absent/disabled for it with a one-line
  reason (personal seat).
- Connect panel: device flow (user code, verification URL, polling, as the OpenAI
  device panel) and token import.
- A Copilot-specific ToS/experimental warning, in the style of the existing ones.
- Model list shows display names; the usage card per §6.8.
- de/en strings.

### 6.10 Documentation

On the branch, before the PR (AGENTS.md): fold this design into
`docs/architecture/` — the vendor chapter (§2, §3, §4 served-flavor table, §5,
§6, §8 sharing matrix, §10 ToS), the API surface and data model references, and
a new ADR (number = highest at finalize + 1; currently 144). Then delete
`docs/superpowers/`.

## 7. Verification

- Unit tests against `httptest` servers for: device flow, exchange,
  refresh-by-exchange under the lock, `needs_reconnect`, host allowlist, header
  set and `X-Initiator` rule, discovery filter, per-row target table, hygiene
  (field and SSE event removal, `[DONE]` drop), usage parsing, share refusal.
- Postgres leg for the migration (provision the DSN as CI does).
- **Live acceptance** on the operator's seat (manual, recorded in the PR):
  Claude Code → `claude-sonnet-5.5` (passthrough, thinking + caching visible in
  usage); Codex → `gpt-5.3-codex` (passthrough); Claude Code → a GPT model and a
  Gemini model (translate); portal chat on each wire; one `/v1/decisions`, one
  `/v1/systemone`, one image generation; the usage card against GitHub's own
  numbers; a forced re-exchange; revoke the grant on github.com →
  `needs_reconnect`.

## 8. Left to the builder

- Token-set field names and the catalog column shape (migration number).
- Where the dispatch layer substitutes the stored API host into the target.
- Whether the editor-version knob is a system setting or per account.
- File-assisted token import: whether, and the exact file format.
- The exact error codes for "not shareable" and "no Copilot seat".
- Whether OpenAI Decisions → System One translation applies to a vendor target.

## 9. Calls made in this design (not yet confirmed by the operator)

- Legacy models without `supported_endpoints` are dropped (§6.5).
- Translate target for a Claude row is Messages, not `/chat/completions` (§6.6).
- Copilot cost stored per request in USD and used as the account's vendor cost
  (§6.8, amends ADR-126).
- `X-Initiator` = `agent` whenever the last user turn carries a tool result
  (§6.4).
- Decisions and images are the last phase and may be cut (§6.6).
- github.com only; GHE.com and GHES out of scope (§3).
- No new feature flag beyond the existing two (§3).
- "Allow overage" defaults to off (§6.8).
- No authorization-code paste flow (§6.3).
