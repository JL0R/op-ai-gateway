# Security, Authentication & Authorization

How OnPrem AI Gateway identifies a caller, decides what that caller may do, and
keeps secrets, headers, and request bodies safe at rest and in transit.

## 1. Overview: authentication surfaces at a glance

The gateway exposes four distinct authentication surfaces, each with a
different trust boundary:

| Surface | Who uses it | Credential | Handled by |
|---|---|---|---|
| Portal session | The browser SPA | `op_ai_gateway_session` cookie + `X-OP-CSRF` header on unsafe methods | `internal/gateway/auth.go` (`authenticateWeb`) |
| Bearer API token | External OpenAI/Anthropic-compatible clients, Codex, Claude Code, service integrations | `Authorization: Bearer <secret>`; on the five Anthropic-protocol routes alternatively `x-api-key: <secret>` when the request has no `Authorization` header | `internal/auth.TokenStore`, `internal/gateway/server.go` (`authenticate`, `requireAnthropicAnyScope`) |
| Internal trusted loopback | The gateway's own background chat-run executor, and the portal's live-transcription WebSocket adapter, calling the gateway itself | `X-OP-Internal-Auth` + `X-OP-Internal-User`, guarded by a per-process secret | `internal/gateway/auth.go` (`authenticateWeb`, for `/v1/chat/completions` and every Portal/Admin/System route) and `internal/gateway/auth_internal_or_bearer.go` (`authenticateInternalOrBearer`, for `/v1/images/generations`, `/v1/images/edits`, `/v1/audio/speech`, `/v1/audio/transcriptions`, `/v1/audio/transcriptions/details`, `/v1/audio/transcriptions/live` and `/v1/audio/voices` only) |
| Agent token | The `op-ai-server-agent` reporting/proxy process on each AI server | `Authorization: Bearer <agent-secret>` against a separate token universe | `internal/gateway/agent_auth.go` |

`/v1/chat/completions` (and its `/openai/v1/` alias) is the one inference
endpoint that accepts **either** a portal session (+ CSRF) **or** a bearer
token — see [§7](#7-request-authentication-decision-flow). `/v1/images/generations`,
`/v1/images/edits`, `/v1/audio/speech`, `/v1/audio/transcriptions` (and its one-shot `/v1/audio/transcriptions/details`
route, the same handler and the same leg),
`/v1/audio/transcriptions/live` and `/v1/audio/voices` (and their `/openai/v1/` aliases) accept
**either** the internal trusted-loopback pair **or** a bearer token, but never a portal
session cookie: they are reachable by the gateway's own background executor over
loopback, never by a logged-in browser (`requireInternalOrBearerAnyScope` → `authenticateInternalOrBearer`,
`internal/gateway/auth_internal_or_bearer.go`; speech is the third user of that leg,
transcription the fourth, the cache-backed voices listing the fifth and the live-transcription relay the sixth: a browser reads
the same cache through the session-cookie `GET /api/portal/model-voices` instead,
[ADR-067](../09-architecture-decisions.md#adr-067--a-persistent-per-mapping-cache-first-used-for-tts-voices-fetched-while-the-model-is-loaded-change-detected-and-read-by-a-picker-and-a-fail-open-routing-filter).
The portal chat's `speech` run kind calls `/v1/audio/speech`
over the loopback pair ([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs)),
and the `transcription` run kind calls `/v1/audio/transcriptions` over it the same way
([ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn)),
so each of those two audio endpoints now has a portal loopback caller (the voices listing has none). The speech relay also has
one session-cookie portal door, `POST /api/portal/voice-chat-synth` (issue #324, described with the Voice Chat ticket below), which
is a separate handler and not this endpoint, so `/v1/audio/speech` itself still takes no cookie,
[ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only),
[ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)). Every remaining inference
endpoint (`/v1/responses`, `/v1/messages`, `/v1/messages/count_tokens`, and the
`/v1/models`, `/openai/v1/models`, `/anthropic/v1/models`, `/api/v1/models` and
`/openai/api/v1/models` model-listing endpoints) is **bearer-only**: no session cookie and no loopback pair is
accepted there at all.

**One short-lived credential sits beside the four surfaces: the live-transcription ticket**
([ADR-072](../09-architecture-decisions.md#adr-072--live-transcription-a-ticket-gated-websocket-carries-the-browsers-pcm-to-the-gateway-which-relays-it-full-duplex-through-a-new-agent-livemodel-route-and-bills-the-input-audio-it-counted-on-a-clean-end-of-input), [ADR-073](../09-architecture-decisions.md#adr-073--portal-live-transcription-loops-back-through-the-public-v1audiotranscriptionslive-one-canonical-relay-that-resolves-admits-guards-and-bills-once)). A browser WebSocket cannot send `X-OP-CSRF` (or any header), so
`GET /api/portal/transcription-live` cannot be CSRF-protected the way every other portal mutation is. The
authenticated, CSRF-protected `POST /api/portal/transcription-live-ticket` mints, after the routing gate (but
**without** the rate/quota/budget admission, which is spent later at `/v1/audio/transcriptions/live`), an
**AES-256-GCM-encrypted, single-use ticket of about 30 seconds** (random per-process key) whose claims carry the
resolved target, the validated audio parameters and the `UserID` (the token id, service and project travel as a
record). The upgrade presents it as a `Sec-WebSocket-Protocol` value, **never** in the URL, and the handler redeems it
**before** `websocket.Accept` (a miss is `401`, no upgrade); `Accept` keeps coder/websocket's default same-origin
check, so a cross-origin upgrade is refused `403`. The ticket is the upgrade's only credential: the handler reads no
session cookie and takes no model, route or rate from the client. What the handler then does with the ticket is the
**loopback leg's newest use** (the sixth user of the bearer-or-loopback leg above): it replays the ticket's `UserID` over the internal trusted-loopback pair to the gateway's own
`POST /v1/audio/transcriptions/live`, so the session is authenticated, admitted once and billed there as that user (a
token-less session principal, never elevated, never a cookie); a bearer client of the same endpoint authenticates
with its token and needs no ticket and no CSRF. The ticket is per process (a ticket opens only on the instance that
minted it), the follow-up being a cross-instance key and single-use store, issue #285
([API Compatibility & Inference §3.8](compatibility-and-inference.md#38-live-transcription-the-bearer-v1-endpoint-and-the-portal-websocket)).

**The Voice Chat ticket is its twin** ([ADR-078](../09-architecture-decisions.md#adr-078--voice-chat-one-orchestration-websocket-composes-the-three-v1-cores-as-a-server-side-state-machine-with-a-pause-tolerant-continuation-window-a-deferred-commit-and-a-playout-aware-half-duplex-gate), issue #312): `POST /api/portal/voice-chat-ticket` is CSRF-protected the same way (`gateway:use`, a session cookie needs `X-OP-CSRF`, a service token is refused), mints after the co-load gate an AES-256-GCM, single-use, about 30 s, per-process-key ticket whose claims carry **three** resolved targets (transcription, chat, speech), the chat, the principal's attribution, the chat's speech settings and the fixed PCM shape, and `GET /api/portal/voice-chat` redeems it from `Sec-WebSocket-Protocol` **before** `websocket.Accept` with the default same-origin check, answering every ticket failure with one `401` body so a replay cannot be told from a forgery. The ticket is a separate typed store with its own AEAD associated data, so a live-transcription ticket cannot be opened as a voice one. The WebSocket then replays the ticket's `UserID` over the internal trusted-loopback pair to three `/v1` cores, each of which authenticates, admits and bills as that token-less session principal; the client never names a model, a chat or a rate. The **half-duplex gate** is a server-side property, not a trust boundary the browser could weaken: mic PCM is discarded in the orchestrator, and a client's `push_start` or `playback_done` can only start a turn from rest or lengthen a drain, and a `pause` or `resume` frame only freezes or restores the drain's own clock (honored only while audio is playing out). The only controls that return to listening are `cancel`, the user's own immediate stop from any state, and phase 3's narrower `stop` from `speaking` or `draining`; both rely on the client having stopped its playback (true barge-in is phase 4).

**The section re-synthesis is a third, ticketless Voice Chat route with the same CSRF rule** ([ADR-080](../09-architecture-decisions.md#adr-080--voice-chat-phase-3-several-ordered-spoken-sections-each-its-own-speech-leg-relayed-in-document-order-with-playback-and-microphone-controls-and-a-combined-system-prompt), issue #324): `POST /api/portal/voice-chat-synth` speaks one stored section's text again where its audio was pruned. It is CSRF-protected exactly as the ticket POST is (`requireWebScope(gateway:use)`: a session cookie needs `X-OP-CSRF` and is refused `403 auth.csrf_required` without it, a bearer carrying `gateway:use` is admitted without it, and a service token is refused `401` whatever it carries), which matters because the call spends the user's speech budget; it is a POST for that reason. It is **not** a way around the bearer-or-loopback rule of the speech endpoint: `/v1/audio/speech` itself still accepts no session cookie, and this route is a separate portal handler that gates its model as the Voice Chat ticket gates its speech leg (`resolveVoiceTTS`, refused `400 portal.voice_chat_tts_unavailable`) and then hands the one speech relay (`inferencePreflight`, `relaySpeech`) a request it built itself from `{text, tts_model, voice?, language?}`, as the caller's own principal. The body names no chat and no run-as token, so the route can read or write no thread, store no blob and bill no one but the caller (one `audio_second` row), and its body is capped at 256 KiB.

## 2. Local password authentication

Users authenticate with an email + password pair (`POST /api/auth/login`,
`internal/gateway/auth.go`). There is no separate password-hashing package per
role — every credential, from the first bootstrap admin to a self-service
password change, flows through `internal/auth/password.go`:

- **Policy**: `ValidatePasswordPolicy` enforces a plaintext length of
  10–200 characters. There are no complexity rules (character classes) —
  length is the only enforced dimension.
- **Hashing**: `HashPassword`/`VerifyPassword` use bcrypt at cost 12. Because
  bcrypt only examines the first 72 bytes of its input, the plaintext is first
  reduced to a fixed-size, ASCII, NUL-free digest — `SHA-256(plaintext)`,
  base64-encoded — before being handed to bcrypt. This lets the 200-character
  policy ceiling be enforced without bcrypt silently truncating (and thus
  ignoring) the tail of a long password.
- Password verification, change (`ChangePassword`), and reset (via the
  set-password token flow, [§6](#6-invite--set-password-one-time-tokens)) all
  call the same two functions — there is exactly one password code path in
  the system.

## 3. Portal sessions and CSRF

A successful login issues a **server-side session**, not a signed/stateless
token: `account.Service.IssueSession` generates a random secret, stores only
`SHA-256(secret)` in the `sessions` table (`internal/auth.HashSecret` — the
same hash function bearer tokens use, see [§4](#4-bearer-api-tokens)), and the
raw secret becomes the cookie value.

**Cookie**: name `op_ai_gateway_session`, `HttpOnly`, `SameSite=Lax`,
`Path=/`. `Secure` is controlled by `OP_AI_GATEWAY_SESSION_COOKIE_SECURE`:
`true`/`false` pins it explicitly; left unset, the gateway defaults it to
`Secure=true` unless the bind address (`OP_AI_GATEWAY_ADDR`) is a loopback
address — i.e. "secure by default, permissive only for local development."

**Two independent expiry clocks**, both re-checked on every
`ResolveSessionDetail` call:

- **Idle TTL** (`OP_AI_GATEWAY_SESSION_IDLE_TTL`, default 12h) — **sliding**.
  Every successful resolution touches `LastSeenAt`; the session dies once it
  has been unused for longer than the idle window, regardless of how much
  total time has passed.
- **Max TTL** (`OP_AI_GATEWAY_SESSION_MAX_TTL`, default 168h / 7 days) — a
  **hard cutoff** fixed at `ExpiresAt = issued_at + maxTTL` at issuance time.
  Activity never extends it; the session dies at that wall-clock instant no
  matter how active it was.

A session is also invalidated immediately if the owning user's status is no
longer `active` (disabling a user calls `DeleteSessionsByUser`, revoking every
outstanding session at once) or if the row simply cannot be found (already
logged out, expired-and-swept, etc.). Any invalid session clears the cookie
and returns `401 auth.session_invalid`.

**A passive read does not slide the idle window.** `ResolveSessionDetail`
touches `LastSeenAt` on every resolution. The one deliberate exception is
`ResolveSessionDetailNoTouch`, used only for the chat-image `<img>` fetches a
browser fans out in bulk (`requireWebScopeNoTouch`): the same validation, no
write, so such a fetch extends nothing ([§13.1](#131-chat-binary-payloads-a-sealed-store-ownership-on-read-a-hardened-serving-url)).

**CSRF**: `authenticateWeb` accepts a session cookie for any method, but for
every *unsafe* method (anything but `GET`/`HEAD`) it additionally requires the
`X-OP-CSRF: 1` header (`csrfOK`), else `403 auth.csrf_required`. Because the
header is not a cookie, it cannot be attached by a cross-site form submission
or `<img>`-style request — only same-origin JavaScript that reads the header
value can set it. Bearer-token requests never need this header (there is no
ambient cookie for a third-party site to ride on).

`GET /api/auth/session` is deliberately public and always returns `200`
(never `401`) — the SPA calls it on every mount to learn its own
authentication state without generating a wall of 401s in the logged-out
case.

## 4. Bearer API tokens

An `auth.Token` (`internal/auth/token_store.go`) is the gateway's single
principal representation — it is what a session, a bearer token, an agent
principal, or the internal loopback all eventually resolve into. Key fields:

| Field | Meaning |
|---|---|
| `Scopes` | see [§10](#10-role-based-access-control) |
| `Kind` | `""`/`"user"` for a normal token, `"service"` for a service-account token (see [§12](#12-delegated--resource-scoped-authorization)) |
| `ModelOverride` / `ModelOverrideRules` | catch-all / per-requested-name rewrite applied before routing; a rule is `{to, offer, hide_target}`, the two switches shaping only this token's model *listing* |
| `UnknownModelRedirect` / `UnknownModelRedirectBlocked` / `UnknownModelFallback` / `LastUsedModel` | the opt-in unknown-model redirect and the marker it aims at — see [Routing & Model Selection §2.1](routing-and-model-selection.md) |
| `ClaudeModelAliases` | the opt-in (default off) that additionally offers the token's eligible local models and groups under generated `anthropic-local-<hash>` ids, in discovery and in resolution — see [below](#claude-model-aliases-are-discovery-and-resolution-not-authorization) |
| `ClaudeEffortCompatibility` | the **retired** opt-in (default off): no code on the request path reads it any more, because per-model reasoning levels replaced it ([API Compatibility & Inference §9.2](compatibility-and-inference.md#92-per-model-reasoning-levels)); the field is still accepted, stored and returned, and still **management-only** to set — see [below](#claude-code-effort-compatibility-is-a-management-only-setting) |
| `AllowedModels` | non-empty only on a service token; a per-model allowlist (empty = every model) |
| `LogCommunication`, `Secret` | this principal's opt-in/secret-visibility flags for [payload capture](#14-capture-redaction-of-sensitive-headers) |
| `PortalChat` | a privacy marker, not a grant: the principal acts for the portal chat (a portal session, or the run token of a portal-started agent session) and is **never captured**; never stored on a token record |
| `ProjectID` | usage-attribution project, user tokens only |
| `ServerOverride`, `ServerOverrideForceUnreachable` | pins every request from this token onto one AI server, bypassing normal routing |

**At rest, a token's secret is never stored** — only
`SHA-256(secret)` (hex-encoded, `auth.HashSecret`) is persisted, and lookup
(`TokenStore.LookupBearer`) re-hashes the presented `Authorization: Bearer
<secret>` value and looks it up by hash. On the Anthropic-protocol routes an
`x-api-key` presented without an `Authorization` header is handed to the same
lookup as `Bearer <value>` (`anthropicCredential`), so there is one resolution
path for both headers. There is no reversible encryption
here because there is nothing to reverse: an active, non-expired match is a
valid token, a miss is not, and the plaintext secret is shown to the operator
exactly once, at creation time. The SQL store's `LookupBearer` also records the
use (`last_used_at`) and folds any read or write failure into a miss, so the
request path fails closed. Re-validating an already admitted credential (a
`/v1/realtime` session's periodic re-check) goes through the optional
`auth.BearerRechecker` instead: `RecheckBearer(ctx, header)` refuses on the same
conditions with `auth.ErrBearerRefused`, writes nothing, honors its context, and
reports a failed read as an error of its own, which the re-check treats as
transient.

A user creates their own tokens with `CreateToken`
(`internal/portal/service.go`); requested scopes are validated against what
the creating principal itself already holds
(`gateway:use` requires the owner to already have `gateway:use` or `admin`;
`admin` requires the owner to already have `admin`) — a token can never grant
its creator more than the creator already has. Service tokens
(`CreateServiceTokenResponse`, `internal/portal/service_services.go`) are
different: they are always minted with the single, hardcoded scope
`llm:invoke` — there is no "requested scopes" step for a service token at
all.

#### Claude model aliases are discovery and resolution, not authorization

The per-token `claude_model_aliases` setting (a plain boolean, default off)
exists on user tokens and on service tokens, written at creation and changeable
by the token update on both (for a service token
`PATCH /api/portal/services/{id}/tokens/{tid}`, issue #421; [HTTP API Surface, Token model
settings](../reference/api-surface.md#token-model-settings)). It serves
**external bearer-token clients**, such as Claude Desktop, that cannot select a
local model under its real id: the token's eligible local models and groups
appear a second time as `anthropic-local-<hash>`, with the real id in
`original_model_id`, and a request naming such an id is resolved to its target
([API Compatibility & Inference
§9.1](compatibility-and-inference.md#91-generated-claude-model-aliases), [Routing
& Model Selection §2.4](routing-and-model-selection.md#24-generated-claude-model-aliases)).
It changes **which name** is requested and listed, never **what a token may
reach**:

- **Access checks run on the effective target.** The alias is resolved in the
  shared inference preflight, before every gate, so the service-token allowlist
  (`modelAllowed`), locked models, the server override, resource-group
  provisioning, capability checks and the principal's rate, quota and budget
  limits all judge the real model. `RequestedModel` keeps the alias the client
  sent, so the usage record carries both names.
- **The discovery-versus-invocation distinction is unchanged.** A listing is
  still a display: an allowlist restricts invocation, not discovery, and an alias
  row is listed because its target is offered to this token under its own name.
  Aliasing adds no reach: a model the token is not offered (hidden, locked,
  outside its resource-group provisioning, or hidden by one of its own
  `hide_target` rules) gets no alias, so `original_model_id` discloses no real id
  the token could not already see, and another token cannot use an alias id it
  computes itself to reach a model it is not offered.
- **A session principal gets no aliases.** The portal session principal
  (`sessionPrincipal`, also behind the loopback pair) never carries the setting,
  so the portal UI lists and resolves no alias. A run-as token does carry its
  token's setting onto the run (`AuthorizeRunAsToken`), exactly like its other
  settings.
- **Both gates fail closed.** With the visibility overlay unreadable, or on a
  store error during resolution, no alias is derived — it would otherwise reveal
  what an operator hid.

#### Claude Code effort compatibility is a management-only setting

**The setting is retired.** The per-token `claude_effort_compatibility` setting
(a plain boolean, default off, on user tokens and service tokens, at creation and
on update) once made Claude Code's `output_config.effort` reach a llama.cpp or
vLLM target. Per-model reasoning levels replaced it ([API Compatibility &
Inference §9.2](compatibility-and-inference.md#92-per-model-reasoning-levels),
[ADR-129](../09-architecture-decisions.md#adr-129--reasoning-levels-are-a-per-mapping-setting-the-gateway-maps-every-requested-effort-onto)):
the effort is always read and mapped, nothing on the request path reads the
column, and the portal no longer shows a toggle. The field is still accepted,
stored and returned, as a deprecated no-op, so existing clients do not break, and
its **authorization rule is unchanged**: it differs from `claude_model_aliases` in
exactly one respect, **who may set it**. The alias flag is an ordinary token
setting that any holder of `gateway:use` may change on their own tokens. The
effort flag was a switch that changed what the gateway sends to the upstream, and
an operator, not an inference credential, decided that, so it stayed a
**management** operation:

- **Who may set it.** An authenticated **portal session** (cookie and CSRF, which
  `authenticateWebSession` already enforced before the handler body runs) or a
  **bearer holding the `admin` scope**. An **inference-only bearer**
  (`gateway:use` / `llm:invoke` without `admin`) never may, **including on its own
  token** and including by creating a token with the opt-in enabled.
- **Why the HTTP gate cannot decide it.** The token routes are guarded by
  `requireWebScope(gateway:use)`, a baseline every user bearer carries, so the
  route cannot tell an inference-only bearer editing its own settings from a
  management principal. The check therefore lives in the **service layer**, the
  single chokepoint no caller can skip, as
  `principalMayManageTokenSetting(owner)` (`internal/portal/authz.go`):
  `owner.ID == "" || isAdmin(owner)`. A session principal, and the gateway's own
  trusted loopback built the same way, comes from `sessionPrincipal` with an
  **empty** `auth.Token.ID` (no `api_tokens` row stands behind it); a bearer's
  principal always carries its token's non-empty id, and is management-capable
  only if it was minted with `admin`. The predicate is deliberately not
  `hasGatewayUse`, which is exactly the scope the bearer already holds.
- **Where it is enforced.** `CreateToken` refuses **only when the request enables
  the flag** (`false` is the default and needs no privilege); `UpdateToken`
  refuses **any present value**, `true` or `false`, so an inference-only bearer
  can neither turn it on nor strip it off, and the foreign-token case stays a
  plain not-found because ownership is checked first; `CreateServiceToken`
  refuses a `true`, after the object gate, so a principal with no access to the
  service gets the same not-found as without the flag (no existence leak);
  `UpdateServiceToken` refuses **any present value**, like `UpdateToken`, after the
  object gate and the token-belongs-to-this-service check, before any field is
  applied. Service
  tokens themselves are already excluded from the token routes by
  `requireWebScope`'s `IsService` rejection.
- **A refusal has no side effect.** The service returns
  `portal.ErrPrincipalForbidden`, HTTP **403 `portal.principal_forbidden`**, before
  any lookup, any field is applied or anything is written, so a request that
  mixes the flag with other edits writes none of them. `CreateToken`'s POST
  handler lists its errors by hand, so it carries its own `ErrPrincipalForbidden`
  row; without it the refusal fell through to the generic 500 instead of a 403.
  It is the one place the sentinel is expected over HTTP ([HTTP API Surface,
  Authorization refusals](../reference/api-surface.md#authorization-refusals-across-the-portal-surface)).
- **Contrast with `claude_model_aliases`, which stays non-gated.** The alias flag
  is changed with the plain `gateway:use` baseline and no further check, because
  it changes only which name is requested and listed ([above](#claude-model-aliases-are-discovery-and-resolution-not-authorization)).
  The two settings are independent switches, written and gated separately:
  holding the right to flip one confers nothing about the other.
- **It grants no reach.** Like the aliases, the setting adds no access: the
  service-token allowlist, locked models, resource-group provisioning, the
  principal limiter and every other gate judge the request exactly as without it,
  and a run-as token carries its token's setting onto the run
  (`AuthorizeRunAsToken` copies the field), while the portal session principal
  itself never has it, so portal chat gets no effort edit.

#### Decision confidence normalization is an ordinary, non-gated token setting

The per-token `decisions_confidence_normalize` setting (a plain boolean, default off, on
user tokens and service tokens, at creation and on update) makes the gateway recompute `confidence`
on the answers of `/v1/decisions` and `/v1/systemone`
([API Compatibility & Inference §3.10](compatibility-and-inference.md#310-openai-decisions),
[ADR-098](../09-architecture-decisions.md#adr-098--openai-decisions-a-request-flavor-decision-modes-a-probe-written-decision_openai-capability-and-a-system-one-translator-phase-2-of-373)).
It is a **sibling of `claude_model_aliases`, not of `claude_effort_compatibility`**: any
holder of `gateway:use` may set it on their own tokens, an inference-only bearer included,
and no `principalMayManageTokenSetting` check applies. The difference from the effort flag
is what it touches: the effort flag changes **what the gateway sends to the upstream**, this
one changes only **a number in the answer the token's own client receives** (the request
reaches the model unchanged), so it confers no reach and no cost that the token did not
already have. Its one operational effect is that the token's passthrough `/v1/decisions` and
`/v1/systemone` answers are buffered rather than streamed (bounded by
`OP_AI_GATEWAY_MAX_DECISIONS_BODY_BYTES`), a memory cost borne per in-flight request of
an opted-in token (a translated `/v1/decisions` answer is buffered for every token). A run-as token carries the setting
onto the run (`AuthorizeRunAsToken` copies the field); the portal session principal itself
never has it.

#### Decision emulation needs the account owner's and the token's opt-in

Answering `/v1/decisions` and `/v1/systemone` by emulation on an OpenAI subscription account's chat model
([Compatibility & Inference §3.10](compatibility-and-inference.md#310-openai-decisions) item 13, [ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380))
takes **two** switches, each default off. The token's `decisions_emulation` is an ordinary, ungated token setting
like `decisions_confidence_normalize` (user and service tokens, on create and update; a run-as token
carries it, `AuthorizeRunAsToken` copies the field): on its own it confers nothing, because it only lets the token use
an account whose owner allowed it. The account's `decision_emulation` is **owner-only**
(`PUT /api/portal/vendor-accounts/{id}/decision-emulation`, the share-usage gate: a co-manager or member is
`403 vendor_account.forbidden`, a stranger and system scope `404`), because it spends the owner's subscription on
classification traffic, which adds to the subscription path's Terms exposure
([External Vendor Accounts §10](external-vendor-accounts.md#10-tos-experimental-status-and-verify-live)). Neither
switch widens reach: the account must still be one the token may use (its per-token vendor access, [External Vendor Accounts
§11](external-vendor-accounts.md#11-per-token-vendor-access), and the share grant), and the
answer is marked (`X-OP-Decision-Emulated: chat`, the usage row's `decision_emulated`).

On a **self-hosted** chat model ([ADR-123](../09-architecture-decisions.md#adr-123--decision-emulation-on-an-openai-subscriptions-chat-model-two-opt-ins-one-structured-output-call-verbalized-probabilities-and-an-emulation-mark-380) part 2, [Compatibility & Inference §3.10](compatibility-and-inference.md#310-openai-decisions)
item 14) the server-side opt-in is the stored `emulate` decision mode, written by whoever may already write the application or the
runtime spec (no new permission: it spends that operator's own capacity), and the token's `decisions_emulation` is still required:
the resolver never makes an emulating mapping a candidate for a token without it, the listings never offer it to one, and the handler
re-checks the flag after the resolve (`404 routing.model_not_capable`).

#### Claude Code token secret shape

A user token can opt into `claude_code_usage_display` (default off). Claude Code shows an
Anthropic subscription's usage limits only when its bearer token (`ANTHROPIC_AUTH_TOKEN`)
is a JWT whose payload `aud` is `claude-gateway`; it decodes the payload and verifies
nothing. A token with the flag therefore gets a secret of the form
`<header>.<payload>.<opaigw_ secret>`, where the header is `{"alg":"none","typ":"JWT"}` and
the payload is `{"aud":"claude-gateway"}`, both base64url. The gateway never parses or
verifies this shape: the whole string is an opaque bearer that is SHA-256 hashed like any
other, and the **third segment, the `opaigw_` secret, is what carries the entropy**. `alg:
none` is harmless because nothing verifies the signature, there is none to forge. The shape is
fixed at issue time: the flag changes only through rotation, which issues a fresh secret in
the requested shape and retires the old one; a PATCH cannot change it
(`portal.token_claude_code_usage_display_requires_rotation`). Service tokens and agent tokens
keep the plain `opaigw_` secret. The shape only makes Claude Code look at the rate-limit
headers; what the gateway sends is described in [Claude Code usage-limit
display](compatibility-and-inference.md#93-claude-code-usage-limit-display).

The option is the "Claude Code token format" and is **not** what decides whether usage limits are
sent. Two separate per-token switches do (issue #420, [ADR-110](../09-architecture-decisions.md#adr-110--usage-limit-signals-leave-the-gateway-only-for-tokens-that-opt-in-and-what-stops-a-retry-survives-without-it)): `send_usage_limits` and
`codex_model_switch_prompt`, both default off. They are ordinary, ungated settings (any principal that may edit
the token may change them) and need no rotation, since they do not shape the secret. A user token takes them on create and
PATCH and always reads them back; a service token takes them on create and on its own PATCH (issue #421) and
reads them back. Without `send_usage_limits` the token receives no `anthropic-ratelimit-unified-*` and no `x-codex-*`
header on any path, only the status codes, `Retry-After`, `X-Should-Retry`, the block bodies and the Codex block's
`x-codex-promo-message`. `codex_model_switch_prompt` counts only together with `send_usage_limits`. Claude Code needs the
token format and `send_usage_limits`; Codex needs only the switch. Migration 112 switched `send_usage_limits` on for user tokens that already had the token format.

#### Codex image target per token

Codex's built-in image tool always asks for the bare model `gpt-image-2`, so a token cannot name a
local image model through it. Every user and service token therefore carries `codex_image_target`
(`api_tokens`, [migration 162](../reference/data-model.md#4-migration-history-171-migrations)):
`auto` (the default and the value every earlier token holds), `off`, or `mapping:<id>`
([ADR-185](../09-architecture-decisions.md#adr-185--codex-image-generation-and-web-search-through-the-gateway-images-on-the-openai-subscription-by-passthrough)). It is an ordinary, **non-gated** setting: it changes where the token's own
image requests go and widens no access, so any editor may set it (it is not a
`principalMayManageTokenSetting` field).

- **Effect.** Only an images request for exactly `gpt-image-2` reads it, in the shared
  `inferenceGate`. `auto` resolves the name like any model. `off` is 404 `routing.no_model_route`
  with no usage row. `mapping:<id>` serves the request from that local image mapping and wins over
  the token's model override and server override; the request is judged as a direct one, so a
  locked model stays unreachable, and a service token's allowlist is judged against the mapping's
  own model name. An unauthorized server-override header is still refused 403.
  [API Compatibility & Inference §3.5 item 8](compatibility-and-inference.md#35-openai-images-edits)
  describes the request path and the body adaptation.
- **Save-time validation.** The shape is always checked (`400 token.codex_image_target_invalid`).
  A **changed** `mapping:<id>` must be reachable by the token's own principal (its owner, or its
  service), never by the caller saving it: the mapping, its application and its server are
  active, resource-group provisioning allows the server, the application serves `openai_images`,
  the mapping's `image` capability is `yes`, the model is not locked, and for a service token the
  model is on the service allowlist (`400 token.codex_image_mapping_invalid`). Server health is
  not read, so the setting does not flicker with a flapping host. Writing the stored value back
  unchanged is accepted even when it has lapsed, so a rename never fails. `""` returns to `auto`.
- **Lapsing.** The token DTO returns the value as stored plus `codex_image_target_active`, false
  while a `mapping:<id>` no longer resolves for the principal. A lapsed value is never cleared or
  replaced: the request path re-checks the same rules (`resolveMappingOverride`) and a lapsed
  mapping is no-route, not another model. One predicate (`codexImageMappingUsable`) serves the
  save check and the active flag; routing, which cannot import the portal, keeps its twin in step
  by tests on both sides.
- **Service tokens.** The portal's picker lists the mappings the **editor** can reach, but the
  backend validates against the token's owner (the service), so a delegate cannot point a service
  token at a model the service itself could not use; a choice the editor sees that the service
  cannot reach is refused with `token.codex_image_mapping_invalid`.
- **Portal.** The token dialog of user and service tokens has a "Codex image generation" select
  (`TokenCodexImageField`): Automatic, Off, and one entry per image mapping the editor can see
  (a model with a `yes` image verdict on a server the editor's provisioning reaches). A stored
  mapping that is no longer active stays selectable under its stored value and is marked "not
  active", so saving the dialog sends it back unchanged. The two refusals have their own labels.

#### Codex web search mode per token

Codex's standalone web search (`POST /v1/alpha/search`, [MCP Gateway §19](mcp-gateway.md#19-codex-standalone-web-search)) is
answered by the OpenAI subscription backend or by the gateway's own search, as the token's `codex_search_mode` says
(`api_tokens`, [migration 163](../reference/data-model.md#4-migration-history-171-migrations); [ADR-185](../09-architecture-decisions.md#adr-185--codex-image-generation-and-web-search-through-the-gateway-images-on-the-openai-subscription-by-passthrough) Part 3):
`auto` (the default and the value every earlier token holds; a stored empty value is read as `auto`), `gateway`, `vendor` or `off`. It is an
ordinary, **non-gated** setting like `codex_image_target`: it widens no access, because the vendor path needs a
subscription account the token may already use and the gateway path needs the token's own hosted web search instance,
so any editor may set it.

- **Effect.** `off` answers every search with a 200 "switched off" line. `gateway` always uses the gateway's search and never
  resolves the model. `auto` and `vendor` resolve the body's model without side effects and send the search to the vendor only for
  an OpenAI subscription target the token may use; every other outcome is the gateway's search. No client header is forwarded to
  the vendor.
- **Admission and the never-4xx rule.** Authentication and scope are the usual 401/403; the principal's rate limit, quota and
  budget are checked for every request that is not `off`, and a denial is a 200 text answer ("usage limit is reached", with an
  optional retry hint) with no usage row. Nothing in the search itself answers 4xx or 5xx except a body that is not JSON (400).
- **Save-time validation.** The value is a closed enum: anything else is `400 token.codex_search_mode_invalid`; `""` on update
  returns to `auto`, an absent field keeps the stored value.
- **Portal.** The token dialog of user and service tokens has a "Codex web search" select (`TokenCodexSearchField`): Automatic,
  Gateway, OpenAI, Off.

#### MCP access per token

Every user and service token carries `mcp_access`: `none` (the default, also for every token that existed before the
column), `all` or `selected`, plus a stored selection of MCP server ids (`mcp_server_ids`). A token reaches no MCP
server until a management principal opts it in ([ADR-165](../09-architecture-decisions.md#adr-165--per-token-mcp-access-defaults-to-none-the-effective-set-is-evaluated-live)).
What a token may call is the **effective set**, evaluated live on every call with no cache: `none` is empty, `all` is
the principal's granted set, `selected` is the granted set intersected with the selection. The granted set is the
enabled servers linked into a resource group the principal is provisioned into (a user directly or through a group, a
service only directly); system scope has no bypass. The token DTO returns the three fields `mcp_access`,
`mcp_server_ids` and `mcp_effective_servers`; the selection is kept even while a server stops being granted, it simply
stops counting. While the MCP module is off the DTO shows an empty effective set and an inactive hosted web search
without reading the grant (the stored selection is still read, so a write-back keeps it). Saving a selection validates every id that is not already in the stored selection against the owner's (or the service's) granted set
(`400 token.mcp_server_not_granted`; an unknown `mcp_access` is `400 token.mcp_access_invalid`), because the store
does not reject an unknown id. A store error while evaluating fails closed (never an allow). A change to the access or
the selection notifies the session layer for that token. **Widening is a management action**, like
`claude_effort_compatibility` (`principalMayManageTokenSetting`): `none` to `selected` or `all`, `selected` to `all`,
adding a server to the selection, or setting a new `hosted_web_search_server_id` is refused with `403
portal.principal_forbidden` unless the caller is a portal session (or the loopback) or an admin-scope bearer, on create and
update of user and service tokens. Otherwise an inference-only bearer handed to a harness with `none` could PATCH
itself, a sibling or a token it mints to `all` and reach every granted server, per-user ones acting with the user's
stored credentials included. Narrowing and writing the token back unchanged stay open to every editor. The call records of one token are readable by whoever may see
the token (`GET /api/portal/tokens/{id}/mcp-calls`, a foreign token is `404`).

The token setting `hosted_web_search_server_id` (user and service tokens, empty = off) names the web search server the
gateway runs for the token's local-model requests. It is independent of `mcp_access` (a token with `none` may still
use it) but is bound by the same grant: a **changed** value must be an enabled server in the principal's granted set
(`400 token.mcp_server_not_granted`) and of kind `builtin_web_search`
(`400 token.hosted_web_search_kind_invalid`); writing the stored value back unchanged is always accepted, so a plain
rename never fails on a lapsed setting. The DTO returns the id as stored plus `hosted_web_search_active`, false while
the server is disabled, deleted, no longer granted or not a web search server. `Service.McpGrantedServer` is the
single check (`ErrMcpServerNotFound` for unknown, disabled and ungranted alike).

For Claude Code the hosted search results reach the client only as per-result `encrypted_content`, sealed with the chat
blob key and bound to the principal (user or service key): the gateway returns a result from a replayed history only to
the principal it was sealed for; another principal's, a tampered or a malformed value is an empty result, never an error
([MCP Gateway §12](mcp-gateway.md#12-hosted-web-search-claude-code-messages)). The envelope's key version is the client's, so it is not trusted:
with a cipher configured every value must open with the cipher, and a plain (version 0) envelope is refused, so a client
cannot forge a result. Only when the portal has no cipher (it then seals with key version 0, the same fallback as chat
blobs) are plain envelopes accepted; the principal binding then holds against reuse by another principal but a client can
forge results for itself, which grants it nothing it could not write into its own prompt.

## 5. Run-as token (`X-OP-Run-As-Token`)

Portal chat runs as the logged-in **session** principal, but the operator may
want a chat run to inherit a *specific stored API token's* limits, model
overrides, project attribution, or server pin instead of the session's
defaults. `X-OP-Run-As-Token` carries that token's **ID** (not its secret —
the caller is already a CSRF-protected authenticated session, so this header
is a capability *selector*, not a credential) on the requests handled by
`handleOpenAIChat` — `/v1/chat/completions` (the path the loopback run
executor actually posts to) and its `/openai/` alias — **and, since the portal
gained image turns, on `/v1/images/generations`, `/v1/images/edits` and their
`/openai/` aliases too**: `handleOpenAIImages` (`internal/gateway/images_handler.go`)
and `handleOpenAIImagesEdit` (`images_edit_handler.go`) carry the identical
block, guarded the identical way, so an image turn started under a
run-as token bills, captures and routes under that token rather than under the
bare session. `handleOpenAISpeech` (`speech_handler.go`) and
`handleOpenAITranscription` (`transcription_handler.go`) apply the same block too, through the
shared `runAsPrincipal` helper, so a speech or transcription call made over the
loopback pair with a run-as header would bill and capture under the token rather than
under the bare session. The flowchart in [§7](#7-request-authentication-decision-flow)
shows the edges into `AuthorizeRunAsToken`; do not read this section as
naming chat completions exclusively.

**The portal models listing is a further consumer, with a stricter rule.**
`GET /api/portal/models` reads the same header from a **session** caller and
computes the listing for the token's principal, so the chat picker shows what a
run with that token can use ([ADR-114](../09-architecture-decisions.md#adr-114--the-token-less-chat-session-carries-a-stored-per-user-vendor-policy-and-the-models-listing-can-be-read-as-a-run-as-token)).
It runs the same `AuthorizeRunAsToken` gate, but where the inference handlers
**silently ignore** the header for a bearer caller, this endpoint **refuses**: a
bearer caller (`token.ID != ""`) sending it gets `403 portal.token_forbidden`,
decided before any lookup. A token that is foreign, unknown or disabled gets the
gate's own `403 portal.token_forbidden` with an identical body, so the answer
does not reveal whether a token id exists. Combined with `?manage=1` the header
is `400 portal.models_run_as_conflict`. The loading counts of the listing use the
run-as principal too.

The gate is the resolved principal's **token id being empty**, not the path and
not the headers the request carries: `token.ID == ""` is true only for the
loopback/session-shaped principal and never for a bearer principal, so the
header structurally cannot act on `/v1/responses` or `/v1/messages`, whose
bearer-derived id is always populated ([API Compatibility & Inference
§12](compatibility-and-inference.md#12-in-portal-chat-playground)).

`portal.Service.AuthorizeRunAsToken(ctx, principal, tokenID)` is the sole
authorization point:

1. The token record must belong to `principal.UserID` and be
   `store.TokenStatusActive` — one user can never run as another user's
   token.
2. The token must not be expired.
3. The resulting principal must itself carry `gateway:use`.

On success, the request proceeds as that token's `auth.Token` — its scopes,
`ModelOverride`/`ModelOverrideRules` and redirect settings, capture flags,
project, and server override, not the session's. This is the mechanism the gateway's own
background chat-run executor uses when it calls back into itself over the
internal trusted-loopback path (`X-OP-Internal-Auth`): it optionally attaches
`X-OP-Run-As-Token` to run the executed step under a specific token's
identity — on its images hop as well as its chat hop, since
`setRunLoopbackHeaders` (`internal/gateway/chat_runs.go`) sets one header set
for both. If the run-as token itself carries a `ServerOverride`, that takes
precedence over any separately-configured chat server override — the
run-as token's own settings always win.

## 6. Invite & set-password one-time tokens

New users are never given a password directly. An admin (`POST
/api/admin/users`, `admin` scope) creates the user in `invited` status and
the gateway issues a one-time **set-password token**
(`internal/account/service.go`, `set_password_tokens` table):

- Only `SHA-256(secret)` is stored (`SecretHash`) — identical pattern to
  sessions and bearer tokens.
- Expiry: `OP_AI_GATEWAY_...` — the invite TTL defaults to 72h from issuance.
- **Single-use**: redemption does not delete the row, it sets `UsedAt`; a
  second redemption attempt with the same secret is rejected because
  `UsedAt != nil`, exactly as if the token had expired.
- Creating a `system_admin` user through this flow requires the *inviting*
  actor to already hold the `system` scope — an `admin` cannot invite a peer
  `system_admin` into existence.
- `ReissueInvite` (used for both "resend invite" and "admin-triggered password
  reset") first invalidates every other outstanding set-password token for
  that user, then issues a fresh one — only the most recently issued link is
  ever valid.
- Disabling a user invalidates all of that user's outstanding set-password
  tokens in the same step that revokes their sessions.

Redemption (`POST /api/auth/set-password`) validates the new password against
the same policy as any other password change, flips the user's status from
`invited` to `active`, and — unless TOTP is in `required` mode (in which case
enrollment happens first, see [§9](#9-totp-two-factor-authentication)) —
immediately issues a session, so accepting an invite logs the user straight
in.

## 7. Request-authentication decision flow

```mermaid
flowchart TD
    A["Incoming request"] --> B{"X-OP-Internal-Auth<br/>matches process secret?"}
    B -- yes --> C["Trusted-loopback principal<br/>(session-shaped, never elevated)"]
    B -- no / absent --> D{"Endpoint class"}

    D -- "Portal / Admin / System<br/>(/api/portal, /api/admin, /api/system)" --> E{"Session cookie present?"}
    E -- yes --> F{"Unsafe method?"}
    F -- yes --> G{"X-OP-CSRF: 1 present?"}
    G -- no --> X1["403 auth.csrf_required"]
    G -- yes --> H["Session principal<br/>(sessionPrincipal)"]
    F -- no --> H
    E -- no --> I{"Authorization: Bearer present?"}
    I -- yes --> J["Bearer principal<br/>(TokenStore.LookupBearer)"]
    I -- no --> X2["401 auth.invalid_token"]
    H --> K{"requireWebScope:<br/>service-token? has scope?"}
    J --> K
    K -- fail --> X3["401 / 403"]
    K -- pass --> L["Handler runs"]

    D -- "/v1/chat/completions<br/>(/openai/v1/... alias)" --> M{"Session cookie OR Bearer?"}
    M --> N["requireWebAnyScope:<br/>gateway:use OR llm:invoke"]
    N -- "session + optional<br/>X-OP-Run-As-Token" --> O["AuthorizeRunAsToken<br/>(ownership + active + scope)"]
    N -- pass --> L

    H -- "GET /api/portal/models<br/>+ X-OP-Run-As-Token<br/>(bearer: 403 before lookup)" --> O

    D -- "/v1/responses,<br/>OpenAI/LM Studio/System One<br/>model-listing endpoints" --> P["Bearer ONLY<br/>(authenticate / requireAnyScope)"]
    P -- no/invalid bearer --> X2
    P -- pass --> L

    D -- "/v1/messages, /v1/messages/count_tokens,<br/>/anthropic/v1/models<br/>(/anthropic/v1/... aliases)" --> AA{"Authorization header present?"}
    AA -- "yes (any value)" --> P
    AA -- no --> AB{"x-api-key non-blank?"}
    AB -- yes --> AC["Same lookup as a bearer<br/>of the x-api-key value<br/>(requireAnthropicAnyScope)"]
    AB -- no --> X2
    AC -- miss --> X2
    AC -- "pass (scope checked)" --> L

    D -- "/v1/images/generations, /v1/images/edits,<br/>/v1/audio/speech, /v1/audio/transcriptions,<br/>/v1/audio/transcriptions/live, /v1/audio/voices<br/>(/openai/v1/... aliases)" --> R{"X-OP-Internal-Auth<br/>matches secret?"}
    R -- yes --> S["Loopback principal<br/>(session-shaped, never elevated)"]
    R -- no --> T{"Authorization: Bearer present?"}
    T -- yes --> U["Bearer principal<br/>(TokenStore.LookupBearer)"]
    T -- no --> X2
    S --> V{"requireInternalOrBearerAnyScope:<br/>gateway:use OR llm:invoke"}
    U --> V
    V -- "loopback + optional<br/>X-OP-Run-As-Token" --> O
    V -- pass --> L

    D -- "/mcp, /mcp/&lt;slug&gt;" --> MA{"MCP module on?"}
    MA -- no --> X4["404 mcp.not_found<br/>(before authentication)"]
    MA -- yes --> MB["Bearer ONLY: opmcp_at_ via ResolveOAuthAccessToken,<br/>any other via LookupBearer (no cookie, no x-api-key)"]
    MB -- no/invalid bearer --> X5["401 + WWW-Authenticate<br/>resource_metadata + scope=mcp<br/>(Bearer realm without a public URL)"]
    MB -- found --> MC{"gateway:use OR llm:invoke,<br/>and mcp_access not none?"}
    MC -- no --> X3
    MC -- yes --> L

    D -- "/api/agent/v1/*" --> Q["Agent bearer secret<br/>vs agent_tokens<br/>(separate token universe)"]
    Q -- pass --> L
```

`/mcp` and `/mcp/<slug>` ([MCP Gateway](mcp-gateway.md)) are bearer-only like the container URL: the
module switch answers first (`404`, so an off module reveals nothing), then the bearer: an OAuth
access token (`opmcp_at_`, [§16](#16-oauth-authorization-server-mcp-only)) through
`ResolveOAuthAccessToken` for the request's resource, any other through `LookupBearer`. A miss is
`401` whose `WWW-Authenticate` names the protected-resource metadata (`resource_metadata`) and
`scope="mcp"` when a public URL is configured, and the plain `Bearer realm` without one. Then the
scope (`gateway:use` or `llm:invoke`) and `mcp_access`; an open stream re-checks all of it every 60 s. The `X-OP-MCP-Source` marker is honoured only with the internal
secret and is removed from every other request (and blanked by nginx).

Note that `/v1/images/generations`, `/v1/images/edits`, `/v1/audio/speech`,
`/v1/audio/transcriptions`, `/v1/audio/transcriptions/live` and `/v1/audio/voices` resolve their principal through `authenticateInternalOrBearer` (`auth_internal_or_bearer.go`)
rather than through `authenticateWeb`. The `X-OP-Internal-Auth` check itself is **not**
duplicated: both entry points call the same `loopbackPrincipal`
(`internal/gateway/auth.go`), so the constant-time secret comparison and its
fail-closed conditions (no configured secret, no user lookup, unknown user)
exist exactly once and cannot drift apart. What differs is only what each one
falls back to when that check does not match — and this endpoint deliberately
has **no session-cookie branch at all**, never node E/H/M's path.

Two authorization helpers sit behind the session/bearer resolution and are
worth naming explicitly because they differ in an easy-to-miss way:

- `requireWebScope`/`requireWebAnyScope` (`internal/gateway/auth.go`) accept
  **either** a session+CSRF **or** a bearer token, and `requireWebScope`
  additionally rejects a service token outright (`Kind=="service"` may never
  reach a Portal/Admin/System route, regardless of what scope it happens to
  carry) — a defense-in-depth measure against a future handler mistakenly
  granting a service token a scope that opens a Portal route.
- `requireScope`/`requireAnyScope` (`internal/gateway/server.go`) accept
  **only** a bearer token (no session fallback) — this is what backs the
  bearer-only inference endpoints in [§1](#1-overview-authentication-surfaces-at-a-glance).

## 8. Agent authentication

Each AI server runs `op-ai-server-agent`, which authenticates to
`/api/agent/v1/*` with its own bearer secret
(`internal/gateway/agent_auth.go`) against `agent_tokens` — a **separate**
lookup and a separate token universe from user/service bearer tokens; an
agent secret cannot be used against `/v1/chat/completions` and vice versa.

The ten agent endpoints (`telemetry`, `stream` (WebSocket), `system-report`,
`ca`, `certificate`, `proxy-routes`, `features`, `runtime-config`,
`runtime-report`, `download/`) are registered on **both**
the public mux and a dedicated agent mux, so an agent can reach the gateway
either over the public listener or over the NetBird mesh listener. Because
the handler functions are shared, the gateway threads *which listener* served
the request through `r.Context()` (`withAgentListenerContext` /
`isAgentListenerRequest`) rather than relying on anything visible in the
handler itself — this is what lets mesh-only behavior (e.g. gating
`/proxy-routes` to mesh traffic, or only recording a telemetry-transport
"seen over TLS" signal when the mesh listener served the request) stay
correct without duplicating handler code per listener.

### 8.1 The structural rule: an agent endpoint's target comes only from the token

**Any resource id that arrives inside an agent payload must be re-resolved back
to the token's own server before it is used for a write.** The token gives the
server id for free, so trusting an id in the body looks harmless — and it is the
shape the whole agent surface must be reviewed against, because it will recur in
the next agent endpoint that accepts an id.

The worked example is the GPU VRAM write-back on the telemetry path. It
originally took its target from the agent-supplied `spec_id` and checked only
whether that spec's numbers were locked, so **an agent authenticated for server A
could name server B's spec and overwrite B's measured VRAM** — and because the
runtime-config document the gateway assembles prefers a measured value over the
operator's estimate, that changed the figure B's *own* agent did its admission
arithmetic against. The fix resolves spec → mapping → application and requires
`application.ServerID == tokenServerID`; the ownership check runs
**unconditionally and before** the lock check, so a cross-server attempt is
logged at Warn even when the spec happens to be locked.

The same write-back also bounds its store fan-out, because it sits on an endpoint
agents hit every second: the agent-supplied array is truncated (256 entries, 64
GPUs each — clamp, never reject, mirroring the hardware-report clamps) *before*
any resolution is attempted, and the resolve outcome is memoized per distinct
spec id **including failures**. A memo that caches only successes looks correct
and reintroduces the unbounded path: without both, a single 1 MiB telemetry POST
could drive roughly 19,000 store reads.

### 8.2 Free-form text from an agent is redacted safe-by-default

A file-mode agent's runtime report carries the effective configuration with
**env values already masked agent-side**, where the plaintext is; the gateway's
structural re-masking on ingest is defence in depth, not a substitute. (The
redaction *test* correspondingly lives agent-side — a gateway-side test would
assert on values that arrive already masked, looking like coverage while proving
nothing.)

The same agent-side mask covers each spec's **config-file content** (issue #257,
[the runtime chapter §3.5](agent-runtime-manager.md#35-config-files-the-agent-writes-before-it-launches-the-child)):
a hand-written file-mode config file can hold a literal secret, so every file
keeps its name and has its content replaced with the `•••` mask, exactly as an
`env` value is. The gateway's ingest mirror of a spec carries no `config_files`
field at all, so the facet — names included — is dropped by the re-parse before
anything is stored. In gateway mode, by contrast, the content is operator text
stored and shipped in the clear, which is why the secret placeholders (`${API_TOKEN}`, `${AGENT_ENV:…}`) are refused in it at submit time
and again by the agent, and why a written file never carries a secret.

`parse_error` is the second, non-obvious leak path into that table, and it needs
its own rule: **a configuration-loader error routinely quotes the offending
line**, so an unparsed secret-bearing line could reach the report even though
`env` values are masked. The rule is an **allow-list over a closed set of
codes**: the field may only ever be one of the classification codes the agent's
wire contract defines (`json_syntax`, `duplicate_spec_id`,
`invalid_config_file_name`, `file_missing`, `read_failed` — see
[the runtime chapter](agent-runtime-manager.md)), anything else is replaced by
a fixed generic constant, and an **empty** value stays empty, because "this
agent reported no parse failure" is not a redaction case at all. Free text has
no path in, whatever the agent sends.

Two earlier rules were tried and both failed, each a reasonable answer to the
half of the problem it could see, and the pair is worth keeping because a
future reader will otherwise re-derive them:

1. **Keep everything before the first `:`, pass a colon-less string through.**
   Leaked in two shapes: a colon-less message survived verbatim (nothing to
   cut), and a secret sitting *before* the first colon survived too — the split
   kept precisely the wrong half.
2. **Keep that prefix only when it looks like a bare classification token**
   (non-empty, bounded length, no whitespace/quote/`=`). That closed the leak
   and broke the field. The actual producer's every error begins `"runtime: "`,
   so the one reachable non-generic output, for every malformed file an
   operator could write, was the single word `runtime` — a token that looks
   like a meaningful subsystem tag and carries no information at all. Worse, it
   had no empty-input case, and `""` is exactly what a *healthy* agent sends
   (the field is `omitempty`), so it rewrote the healthy case into
   `"config parse error"`: every file-mode agent whose config parsed perfectly
   was stored, and shown in the portal, as one that had failed to parse — with
   the portal suppressing the config view on exactly that field.

The lesson generalises past this field: a redaction heuristic negotiates
between hiding content and reporting a diagnosis, and loses both. Stating what
the field **may contain** ends that negotiation instead of picking a winner,
and it makes both sides readable against the same contract.

### 8.3 What a gateway-authored launch spec may not reach

The [agent-managed model runtime](agent-runtime-manager.md) lets the portal
author a command line that an agent then executes. Three guards make that
acceptable, each of which reads as an arbitrary restriction on a convenience
feature — and removing any one converts portal write access into agent-identity
theft or an allowlist bypass:

1. **`${AGENT_ENV:…}` refuses the agent's own `OP_AGENT_*` namespace**, before
   `getenv` is even consulted. Without it a portal-authored spec could read
   `OP_AGENT_TOKEN` — the bearer secret that authenticates the certificate
   endpoint which issues a **private key** — simply by referencing it in an
   argument or env value that a model process then echoes. The refusal names the
   variable but never a value, and applies identically to `args` and `env`.
2. **The child's environment is built from scratch**: only the spec's expanded
   env plus a small OS-appropriate base — `PATH`, `HOME`, `USERPROFILE`,
   `LOCALAPPDATA`, `SYSTEMROOT`, `WINDIR` — copied from the agent's own
   environment *where present*. Never the agent's full environment, which holds
   that bearer token and every other model's secrets.
3. **A spec `env` key naming one of those base variables is refused outright**,
   in any capitalisation. Permitting the override would reopen the
   relative-binary resolution path the absolute-path allowlist closes, by
   steering a permitted binary's dynamic linker, its Windows DLL search
   (`SystemRoot`) or any helper it shells out to. The reservation set *is* the
   base set — one list in the code, so a name can never be copied into the base
   while remaining spec-overridable.

The hard boundary on *what may execute at all* is the agent-local allowlist, not
the portal's RBAC: `LocalPolicy.Permit` refuses every spec when the binary
allowlist is empty, then matches the binary **exactly** against it, then checks
`work_dir` containment with `filepath.Clean` on both sides plus a
**separator-boundary** comparison — which rejects both `../` traversal and the
sibling-prefix case (`/srv/models-evil` must not pass a `/srv/models` rule; a
naive `strings.HasPrefix` does). Containment is lexical and does **not** resolve
symlinks, deliberately: see
[§11.1 Operational risks](../11-risks-and-technical-debt.md) for why
`EvalSymlinks` would be strictly worse. One operational consequence worth
documenting: **once permitted directories are configured, a spec with an empty
`work_dir` is refused outright**, so configuring them makes `work_dir` mandatory
on every spec — otherwise every spec fails with an inexplicable
`not_permitted`.

What the agent may **read** for the gateway is a separate boundary with its own
rules. A spec can name log files for the agent to tail into the live log
(`log_files`, agent 0.26.0), and the agent opens one only strictly below the
instance's own `${CONFIG_DIR}` or an entry of the agent-local
`runtime_allowed_log_dirs` (**empty means `${CONFIG_DIR}` only**). Unlike the
lexical `work_dir` check above, this containment is anchored: the open goes
through an `os.Root` at the matched directory, so a symlink, junction or `..` out
of it is refused by construction, and a file with more than one hard link is
refused too. Refusals name the setting, never a path, and the agent masks literal
occurrences of its own resolved secrets in the text before it is retained
([Agent-Managed Model Runtime §3.1.3](agent-runtime-manager.md#313-runtime_allowed_log_dirs-which-files-the-agent-may-read),
[ADR-121](../09-architecture-decisions.md#adr-121--the-agent-may-read-files-the-gateway-names-under-these-rules)).

Authorization for runtime *writes* introduces no new RBAC rule: it is exactly the
model-mapping write rule — `system` scope, membership in the server's owner list,
or admin-group delegation carrying `can_manage_servers`. **Plain `admin` is not
sufficient.** The portal deliberately gets no new top-level view (no `views.tsx`
entry) so no new RBAC surface appears at all. Every runtime portal method
authorizes **inside `portal.Service`**, never in the gateway handler:
runtime-spec CRUD via `authorizeMapping` (mapping → application → server, with
all failures collapsed to a 404), co-residency and warnings via
`authorizeApplication`, and GPU budgets and the report/SSE views via
`authorizeServer`. The gateway handlers do nothing beyond the web-scope check
and, for the SSE stream, an ownership check **before the first stream byte**. A
new runtime endpoint added at the gateway layer on the assumption that "authz is
handled upstream" would be unauthenticated for resource ownership.

Certificate issuance and mTLS between the gateway and its agents is covered in
[Certificates & TLS](certificates-tls.md); the mesh listener itself in
[Networking & Mesh](networking-mesh.md).

### 8.4 RPC clusters: rights on every server, consent and anonymous positions

A llama.cpp RPC cluster head drives processes on **other** servers
([ADR-096](../09-architecture-decisions.md#adr-096--llamacpp-rpc-cluster-mode-the-gateway-starts-members-first-and-stays-off-the-data-path-transport-and-network-are-chosen-per-cluster)):
its members allocate memory and run graphs on their hosts' devices for whoever
holds them, over a protocol with no authentication. So a cluster crosses the
server boundary the runtime write rule above was built on, and four rules keep
that from becoming a way around it (`internal/portal/service_cluster.go`):

1. **Rights on every server involved.** A head write that changes the
   membership, the member mode, the network, the transport or the head's binary
   needs the runtime write rule on the head's server **and** on every member
   server the write keeps or adds. A member the write drops needs no rights on
   its server, and turning the cluster off needs the head's rights only, as
   deleting the head always did: removal only frees the member host, while
   consent and rights protect additions. A write that changes none of them
   needs it on the head's server only, so a member on a server the caller
   cannot see never locks them out of their own head. Manual member specs, a server's RPC
   settings and its binary inventory authorize through `authorizeServer`, and
   the member usage reset needs both the head's mapping and the member's server.
2. **The member side's consent, with no bypass.** A member admits a head only
   when one of the head server's admin groups is in its consent list: the
   server's `rpc_allowed_head_groups` for an automatic member, the manual
   spec's `allowed_head_groups` for a manual one; an empty list means the
   member server's own admin groups. Consent binds **every** caller, system
   scope included, at save, in the candidate list and in the derivation, which
   re-checks it for every document: withdrawing consent takes the member away
   from the head (`runtime.cluster_member_consent_withdrawn`), and a system-scope
   save past it would only store a head that is never pushed. A system admin who
   wants a cross-group member sets the member's consent groups. Any existing
   admin-tier group may be named, since the member's owner may consent to a
   group they do not manage.
3. **404, never a hint.** A member server the caller may not manage, or whose
   consent does not admit the head, is `server.not_found`, checked **before**
   any member check that would read that server's settings (its RPC switch, its
   binaries, its addresses), so a refusal never tells a caller about a server it
   may not use. The candidate list offers only servers that pass both. Refusals
   that name a server or a binary carry that detail only for a caller who may
   see the server; `runtime.cluster_member_in_use` names the head's server only
   when the caller may manage it.
4. **Positions, not names.** A member on a server the caller may not manage
   appears in the head's read view by its position alone (`visible: false`),
   contributes only to the totals, adds no warning, and leaves the network
   default empty; `cluster_status` names members, breaches and peaks by position
   only; and an inference refusal may name the recorded cause code and member
   position, never a server name
   ([Routing & Model Selection §11](routing-and-model-selection.md#11-cluster-heads-the-cluster-gate)).
   A member's energy share appears only aggregated, under the member server,
   within the reader's own usage scope, never as another principal's request
   ([Telemetry §8.4.5](telemetry-usage-observability.md#845-cost-and-currency)).

On the member host the agent enforces what the gateway configured, and no more:
it binds only the address the gateway pushed, the relay admits only the head's
addresses, and the observer reports any other peer as a breach
([Agent-Managed Model Runtime §3.6](agent-runtime-manager.md#36-rpc-cluster-members-and-heads)).
The residual exposures (a `lan` direct member open to its network, DNS in the
`lan` allowlist, a routing head on the mesh) are recorded in
[§11 risks](../11-risks-and-technical-debt.md#111-operational-risks) and
[Networking & Mesh §12](networking-mesh.md#12-rpc-cluster-policies-op-gw-rpc).

## 9. TOTP two-factor authentication

`internal/totp` implements RFC 6238 (HMAC-SHA1, 6 digits, 30-second step, ±1
step / 30s clock-skew tolerance) using only the standard library for the
algorithm, plus the MIT-licensed `github.com/skip2/go-qrcode` to render the
enrollment QR code. Verification (`Verify`) uses a constant-time comparison
across every candidate step so response timing cannot reveal which step (if
any) matched, and it never panics or returns an error — a malformed secret or
code simply verifies to `false`.

**Pending vs. live secret.** A user has up to two TOTP secrets in play at
once: `TOTPPendingSecret` (freshly generated, unconfirmed) and `TOTPSecret`
(the live secret actually checked at login). `SetPendingTOTP` only ever
writes the pending slot; `ConfirmTOTP` is the *only* path that can promote a
pending secret into the live one (and set `TOTPEnabled=true`). This
separation means a hijacked session cookie alone — which carries no proof of
possessing the physical authenticator — can never rebind or downgrade an
already-enrolled account's 2FA: re-enrolling while already enabled
(`handleTOTPEnroll`) demands a valid **current** TOTP code as step-up proof
before a new pending secret is even generated.

**Sealed at rest.** Both TOTP secret columns are sealed with the same
`enc:`/`plain:` envelope convention described in
[§13](#13-secrets-at-rest), keyed by the capture encryption key — never
stored as plaintext on a disk-backed store.

**Org-wide mode** (`totp_mode`, a system setting: `off` / `optional` /
`required`, default `off`) governs login gating in
`handleAuthLogin` (`internal/gateway/auth.go`):

| Situation | Behavior |
|---|---|
| User already `TOTPEnabled`, mode ≠ `off` | Always challenged for a code — enrollment "sticks" even if the org later relaxes the mode |
| Mode = `required`, user not yet enrolled | Login and first-time enrollment happen in the same round trip: an empty code returns a QR/secret (`totp_enrollment_required`); submitting a valid code confirms enrollment **and** issues the session in one step |
| Mode = `optional`/`off`, user not enrolled | Password alone is sufficient |

Self-service disable (`DELETE /api/portal/totp`) is blocked with `409
auth.totp_disable_forbidden` only while mode is `required`; it is always
allowed under `optional`/`off` — including removing a now-stale enrollment
after an org turns TOTP off entirely. An admin can also force-clear a user's
TOTP (`ResetTOTP`) without knowing any code, which — like disabling a user —
revokes all of that user's sessions in the same step.

## 10. Role-based access control

**Roles** are a flat, informal hierarchy — `user` < `admin` < `system_admin`
— expressed only as scope grants and a handful of role-string comparisons;
there is no numeric rank function anywhere in the codebase. Every session
resolves to an `auth.Token` via `sessionPrincipal`
(`internal/gateway/auth.go`):

| Role | Base scope | `admin` scope | `system` scope |
|---|---|---|---|
| `user` | `gateway:use` | — | — |
| `admin` | `gateway:use` | ✓ | — |
| `system_admin` (not elevated) | `gateway:use` | ✓ | — |
| `system_admin` (elevated — [step-up mode](#system-admin-step-up-mode)) | `gateway:use` | ✓ | ✓ |

The `system` scope is the load-bearing distinction: a `system_admin` who has
not stepped up is, for authorization purposes, indistinguishable from a plain
`admin` on every scope check. Only an active step-up elevates them to
`system`.

**Who may create/promote/demote a `system_admin`**: enforced inline in
`account.Service.UpdateUser`/`InviteUser` — if the *current* role is
`system_admin`, or the update would *make* it one, the acting principal must
itself carry the `system` scope, else `ErrForbiddenRole`. An `admin` can
create or manage other `admin`/`user` accounts freely, but can never touch a
`system_admin` account's role, and can never promote anyone into that role.

**Last-active-admin / last-active-system_admin guards**: any role or status
change that would leave zero other *active* admin-capable users
(`admin` **or** `system_admin` — both count) is rejected with `ErrLastAdmin`;
any change that would leave zero other active `system_admin` users is
rejected with `ErrLastSystemAdmin`. Both guards fire on demotion (role change
away from the protected set) and on deactivation alike — you cannot lock
yourself, or anyone else, out of the last administrative account by either
route.

**Self-service vs. admin update** share one `UserUpdate` struct but are
enforced through two different entry points:

- `UpdateUser` (admin-facing) honors `Role`/`Status` in addition to profile
  fields, and runs every guard above.
- `UpdateOwnProfile` (self-service — language, chat-capture flags) **never
  reads** `Role`/`Status` off the same struct at all, even when the caller
  happens to be a `system_admin` editing their own profile — there is nothing
  to guard because those fields are structurally inert on this path.

### System-Admin step-up mode

A `system_admin` does not carry the `system` scope by default — they must
explicitly elevate (`POST /api/portal/system-admin-mode`), optionally proving
their password again (gated by the `system_admin_mode_require_password`
system setting), before scope checks against `system` start passing. The
elevation is stored per-session as `sessions.elevated_until`
(`SetSessionElevation`) — a **hard** expiry (no sliding renewal on activity),
sized by `OP_AI_GATEWAY_SYSTEM_ADMIN_MODE_TTL_SECONDS` (default 900s / 15
minutes). `DELETE /api/portal/system-admin-mode` (or simply letting the TTL
lapse) drops back to unelevated `admin`-only behavior. Because elevation is a
per-*session* property, opening a second browser/tab with the same user does
not inherit it — each session must step up independently.

### Admin-groups and delegated management

Beyond the three roles, `user_groups` forms a three-tier hierarchy —
`system` → `admin` → `user` — with each group having exactly one **owner**,
any number of **managers**, and any number of plain **members**:

- The **owner** (or a `system`-scope caller) is the only one who may promote/
  demote managers, transfer ownership, or change a manager's permission
  flags.
- A **manager** (`user_group_managers` row) carries six independent boolean
  permission flags — `can_manage_users`, `can_manage_group`,
  `can_manage_servers`, `can_manage_services`, `can_manage_resources`,
  `can_manage_vendor_accounts` — not a
  bitmask, six separate columns, each defaulting to `true` for a new
  manager row.
- A plain **member** has no management capability at all.

An `admin`-tier group can then be **linked** to a specific resource — an AI
server (`server_admin_groups`), a service account
(`service_admin_groups`), a resource group
(`resource_group_admin_groups`), or a shared vendor account
(`vendor_account_admin_groups`) — and any owner/manager of that group with
the matching `can_manage_*` flag gets owner-equivalent rights **on that one
resource**, without needing the `admin` scope at all. (A vendor account is the one
exception to "owner-equivalent": what a co-manager may do depends on the account's share
level, [§12](#12-delegated--resource-scoped-authorization).) This is deliberately
narrower than a global admin bypass: see the comparison table in
[§12](#12-delegated--resource-scoped-authorization).

## 11. RBAC structure

```mermaid
flowchart TB
    subgraph Roles["Roles (store.User.Role)"]
        U["user"]
        AD["admin"]
        SA["system_admin"]
    end

    subgraph Scopes["auth.Token scopes"]
        GU["gateway:use"]
        ADS["admin scope"]
        SYS["system scope"]
    end

    U -->|always| GU
    AD -->|always| GU
    AD -->|always| ADS
    SA -->|always| GU
    SA -->|always| ADS
    SA -.->|"only while session<br/>is elevated (step-up)"| SYS

    subgraph Groups["Admin-groups (user_groups, tier=admin)"]
        OWN["owner"]
        MGR["manager<br/>(6 boolean flags)"]
        MEM["member"]
    end

    OWN -->|"all 6 flags implicitly"| MGR
    MGR -->|"can_manage_servers"| SRV["server_admin_groups<br/>-> AI server(s)"]
    MGR -->|"can_manage_storage_servers"| STO["server_admin_groups<br/>-> storage server(s)"]
    MGR -->|"can_manage_services"| SVC["service_admin_groups<br/>-> service account(s)"]
    MGR -->|"can_manage_resources"| RG["resource_group_admin_groups<br/>-> resource group(s)"]
    MGR -->|"can_manage_vendor_accounts"| VA["vendor_account_admin_groups<br/>-> vendor account(s)"]
    MGR -->|"can_manage_users"| USRS["users assignable<br/>into the group"]

    SRV -.->|"owner-equivalent,<br/>scoped to that resource"| ADS
    STO -.->|"owner-equivalent,<br/>scoped to that resource"| ADS
    SVC -.->|"owner-equivalent,<br/>scoped to that resource"| ADS
    RG -.->|"owner-equivalent,<br/>scoped to that resource"| ADS
    VA -.->|"by share level,<br/>scoped to that account"| ADS
```

## 12. Delegated & resource-scoped authorization

Server/application/model-mapping management deliberately does **not** grant
a bare `admin` scope blanket access. The single choke point is
`portal.Service.authorizeServer`, and application/mapping authorization
delegate straight up to it:

```mermaid
flowchart LR
    M["authorizeMapping"] --> A["authorizeApplication"]
    A --> S["authorizeServer"]
    S --> D{"principal.HasScope<br/>('system')?"}
    D -- yes --> OK["authorized"]
    D -- no --> E{"principal.UserID in<br/>server_owners?"}
    E -- yes --> OK
    E -- no --> F{"principal co-manages<br/>a linked admin-group<br/>with can_manage_servers?"}
    F -- yes --> OK
    F -- no --> NF["ErrServerNotFound<br/>(404 — no existence leak,<br/>never a distinguishable 403)"]
```

A plain `admin` scope with no ownership and no delegated group reach gets the
exact same 404 as an anonymous stranger — this replaced an earlier "any admin
manages every server" bypass. The per-model server list's `can_load` flag
(`ModelServers`) asks `authorizeServer` too, so a row offers a Load exactly
when the Load starter would authorize it. The same no-existence-leak collapsing pattern
(a missing/forbidden target both surface as "not found") is reused for user
management (`ManageableUserIDs`) and every resource type below.

**Server roles and the infrastructure rule.** A server carries the role `ai`,
`storage`, `workload` or a combination, and each role has its own right (`can_manage_servers`,
`can_manage_storage_servers`, `can_manage_workload_servers`). The AI-side choke point above stays
`authorizeServer`, which now also requires the `ai` role; `authorizeStorageServer`
is its storage twin, `authorizeWorkloadServer` the workload twin (404 without the role or the right) and `authorizeServerView` admits a holder of any carried
role. The view gate serves only read-only server surfaces (the server DTO, ping,
telemetry and hardware, the agent-token status); everything AI-side behind a server
stays on `authorizeServer`, including the runtime status and runtime log streams,
benchmark status and events and the running-benchmark list, so a storage-only manager
of a dual-role server gets the stranger's 404 there (and subscribing to a log stream,
which switches the agent's log output on, is never open to them). Server **infrastructure** (update, admin-group links, delete, energy
config, agent-token generate/revoke, NetBird key, certificate and HTTPS-switch
overrides, resource-group membership, role changes) goes through
`authorizeServerInfra`: the caller needs the right of **every** role the server
carries, otherwise 404 when none is held (no existence leak) or
`403 server.role_right_missing` when only some are (agent-token generate and
revoke answer it like every other infrastructure endpoint). A role change also
refuses removing a role that is in use with `409 server.role_in_use`: `ai` while the
server has applications, `storage` while the server is the source of a queued or
running storage job (an upload, import or package delete, or a copy it serves).
Owners and `system` always pass, and an `ai`-only server behaves exactly as before
([Storage Servers §2](storage-servers.md#2-rights),
[ADR-131](../09-architecture-decisions.md#adr-131--server-roles-and-the-per-role-infrastructure-rule)).
The workload right `can_manage_workload_servers` is off by default (in the SQL default, the memory
directory and the portal's default permission set), is held implicitly by owners and system scope, and is
independent of the other two flags: neither grants it and it grants neither. Controlling Docker or QEMU on a
host is root-equivalent there, so a workload kind is usable only with **two keys**, the portal enablement and
the agent's local opt-in, which only the host's operator can set (file or environment, no flag form); the
agent process itself probes the host and the root helper is not involved, and the agent's report is kept in
gateway memory only so that withdrawing every opt-in takes effect at once
([Workload Servers](workload-servers.md),
[ADR-159](../09-architecture-decisions.md#adr-159--a-workload-kind-needs-both-keys-portal-enablement-and-an-agent-opt-in-probed-by-the-agent-process-itself)).

Storage-access provisions on a resource group are a separate set that needs the
storage right on a storage server in the group
([ADR-132](../09-architecture-decisions.md#adr-132--storage-access-provisions-are-a-separate-set-and-never-grant-routing)).

The package catalog of a storage server has a **view** tier below the manage right
(`authorizeStorageCatalog`): a caller who reaches the server through a storage-access
provision reads the catalog (`can_manage` false, the Hugging Face token indicator hidden)
and nothing else, while every write and every job, upload and import route needs the storage
right (`authorizeStorageManage`: 403 `storage.manage_forbidden` for a viewer, 404 for a
stranger) ([Storage Servers §2](storage-servers.md#2-rights)). The storage listener of an
agent is authorized by a **per-upload session secret** the browser never sees: the gateway
holds it sealed, the agent only its SHA-256, and a bearer that does not hash to it is refused
before any session state is revealed ([ADR-134](../09-architecture-decisions.md#adr-134--upload-bytes-stream-chunk-by-chunk-through-the-gateway-to-a-per-session-secret-storage-listener-and-are-never-stored-there)).

**Copying a package onto an AI server** is authorized by a **triple** at job creation: the
source storage server must be catalog-visible to the caller (`authorizeStorageCatalog`, else
404), the package must be `ready`, and every target must pass `authorizeServer` (an `ai`-role
server the caller manages; a target that fails it is that target's `server.not_found` result,
never a request error). The job records the initiating user. **Cancel** is open to the source's
storage manager (`authorizeStorageManage`) **or** any caller who passes `authorizeServer` on the
target; others get the source's `404`, or `403 storage.manage_forbidden` for a viewer. The
server-scope job list is behind `authorizeServer` of the target, and a caller who cannot see
the source's catalog gets a **reduced** job (no source id, no source package id, no
snapshot files or hashes, no free-text error). The storage-scope job list of a server
lists only the jobs whose source it is; a copy **onto** a dual-role server from another
storage server is an AI-side job and appears only in that server-scope list, so a
storage-side manager never reads a hidden source's catalog data through it. On the wire a copy is authorized per job: the storage listener checks, in
order, that the grant exists and has not expired, that the bearer hashes to the job's
`secret_sha256` (constant time), that the remote IP is one of the grant's `requester_addrs`,
and that the file is still what the grant says; the secret is sealed at rest on the gateway
and in the target's transfer cache, and the target verifies every file against the gateway's
manifest, never against the storage server
([Storage Servers §16](storage-servers.md#16-copy-jobs),
[ADR-135](../09-architecture-decisions.md#adr-135--the-copy-target-pulls-under-a-per-job-secret-bound-to-package-requester-and-expiry-verifies-against-the-gateway-catalog-stages-inside-the-install-dir-and-renames-atomically)).

**Installed packages on an AI server** are read and deleted behind `authorizeServer(target)`:
whoever manages the AI server sees what its agent reports as installed and may delete it.
A delete additionally needs the agent to declare **both** `runtime_installed_binaries` and
`storage_target` (otherwise `409 storage.installed_packages_unsupported`): the first makes
the installed inventory exist, the second is the gate of the document section the delete
is delivered in, so a delete is never accepted for an agent that would not be handed it.
The `delete_installed` job has no source, its outcome is accepted only from the target, and
it is absent from every storage-scope job list. The agent removes only what its ledger lists,
by byte-exact name, and refuses while a running instance uses a binary of the package
([Storage Servers §19](storage-servers.md#19-installed-packages-and-their-deletion)). **Verifying**
an installed package (`POST .../installed-packages/{installJobId}/verify`) takes the same
right and gates, plus the agent feature `installed_verify` (otherwise `409
storage.installed_verify_unsupported`); its `installed_verify` job has no source either, its
outcome is accepted only from the target, and it only reads: the agent re-hashes the package
against its ledger and reports the first mismatching path relative to the package root, never an
absolute one ([§19.1](storage-servers.md#191-verifying-an-installed-package-on-demand)). Whether
an installed binary may **run** is not a gateway right at all: only the agent-local
`runtime_allow_installed_binaries` decides it
([ADR-137](../09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start)).

#### Storage servers: threats and defences

The security summary of the storage-server feature
([Storage Servers](storage-servers.md)):

| Threat | Defence |
|---|---|
| Someone copies onto a server they do not manage | `authorizeServer(target)` at job creation; the job is bound to its target server; an invisible server is a `404` (as that target's result) |
| Someone reads a storage server they may not see | A separate storage-access provision in resource groups, never coupled to routing ([ADR-132](../09-architecture-decisions.md#adr-132--storage-access-provisions-are-a-separate-set-and-never-grant-routing)); fail closed outside any resource group |
| A third party pulls from a storage listener | A per-job secret bound to package, requesting server addresses and expiry, only its hash on the storage side; TLS, or plaintext only on the mesh or loopback |
| A manipulated file at the storage server or in transit | The target verifies every file against the gateway catalog's SHA-256 before it becomes visible; the storage agent re-checks before serving; a binary's extraction must reproduce the catalogued listing exactly |
| Path traversal through names or archive entries | Names are single validated segments; final paths are computed by the agent from its own config; archives are validated at ingest and again at extraction through an `os.Root` |
| The gateway alone makes a new binary run | Impossible without the agent-local `runtime_allow_installed_binaries` opt-in, which no document can carry ([ADR-137](../09-architecture-decisions.md#adr-137--installed-binaries-run-only-under-the-agent-local-opt-in-bound-to-the-ledger-hashes-of-the-whole-package-and-re-verified-before-every-start)) |
| The gateway alone makes an install script run | Impossible without the agent-local `install_allow_scripts` opt-in, which no document can carry; a script package is offered only to an agent that declares `install_scripts`, and the target reads the script and the platform from its own verified copy of the archive ([ADR-139](../09-architecture-decisions.md#adr-139--install-packages-run-an-sh-script-at-the-final-path-under-a-local-opt-in-are-sealed-and-snapshotted-and-are-verified-off-the-event-loop-wsl-targets-use-the-linux-agent-binary-as-a-stateless-helper)) |
| An install script runs as root | Refused: natively while the agent runs as uid 0 (`install.script_root_refused`), in WSL `runtime_wsl_user` may not be root and the helper refuses uid 0; never natively on Windows |
| An installed binary, or a shared library or DLL beside it, is swapped or a file is planted later | Before a start the package is verified off the runtime loop and the result may be at most 30 s old: the ledger hashes of **every** file of a legacy or script-less package, or the snapshot of a package built by a script (types, permission bits, sizes, hashes and link targets); an unlisted file or link refuses it, and only declared entry points may start. A changed tree also shows in the portal (**State changed**), display only. Precondition: the install directories are writable only by the agent's account; on Unix the agent warns at startup when one is group- or world-writable, on Windows the operator must set the ACL |
| A shared package a dependant loads (a CUDA runtime) is swapped, removed or joined by a planted library | Before any start of a ledger file, however the binary was permitted, its own package and every shared package that package depends on are re-verified off the runtime loop with the same checks and hash cache, and only then are its root and declared `library_dirs` (real directories below `<install_binaries_dir>/.shared/`) put on `PATH`, `LD_LIBRARY_PATH` or `DYLD_LIBRARY_PATH`; a missing or changed shared package refuses the start (`runtime.dependency_mismatch`), a changed own package with the opt-in refusal. The gateway can name no directory, WSL targets get no shared packages, and the same writer precondition and verify-to-exec residual apply ([ADR-154](../09-architecture-decisions.md#adr-154--dependants-start-with-their-shared-libraries-on-the-library-path-re-verified-like-the-binary)) |
| A hard link to an installed file the agent does not know (an alias under another name, or a link that lets a file outside the package share its inode) | A recorded file may have more than one link only when it is recorded `Linked` (hardlinked installs), is its store entry's inode, and every other link is a recorded `Linked` path of the same bytes and mode below the same install directory, reached through real directories; any other extra link fails the package as `extra link`, with or without the opt-in. A check racing a sibling's link change reads the count again and refuses while it keeps moving ([ADR-157](../09-architecture-decisions.md#adr-157--ai-servers-may-hardlink-identical-installed-files-under-a-local-opt-in)) |
| The gateway alone makes the agent hard-link installed files | Impossible without the agent-local `install_dedup_hardlinks` opt-in, which no document can carry; scripted packages, WSL targets and files on another volume are never linked, and store entries are read-only |
| **Residual (hardlinked installs, models):** a write that bypasses the read-only bit changes every package sharing the inode | **Accepted by the operator with the opt-in.** A process of the agent's account (or an administrator) can clear the read-only bit and write a store entry; that changes every package linking it. Binaries are re-hashed before every start, so such a change refuses every affected start; models are not hashed at start (in mode B neither), so for model files the opt-in widens the effect of such a write from one package to every package sharing the inode. No automatic check covers a model file after its install; the operator-triggered **Verify** of an installed package re-hashes every file of it against the ledger in both modes, without the hash cache, and reports the first mismatching path relative to the package root ([Storage Servers §19.1](storage-servers.md#191-verifying-an-installed-package-on-demand), [ADR-157](../09-architecture-decisions.md#adr-157--ai-servers-may-hardlink-identical-installed-files-under-a-local-opt-in)) |
| A forged install ledger | The ledger lives beside the runtime cache, never inside an install or storage directory (`Validate` refuses such a layout), mode `0600`; a corrupt ledger permits nothing |
| A delete removes a file the agent did not install | The agent removes only the ledger's byte-exact names (for a snapshot package the snapshot's), through an `os.Root`, never through a link; content not in a snapshot fails the delete (`install.package_changed`) |
| A malicious package or install script | **Not defended.** A script and what it builds are trusted as far as the account they run as: they can write the ledger natively, undo the seal and detach processes with `setsid`. Whether a package is trustworthy is the operator's decision ([Storage Servers §20](storage-servers.md#20-install-packages-descriptor-scripts-and-snapshots)) |
| Hugging Face token leak | The token exists only on the storage server, as the value of an environment variable the agent configuration names |
| A disk filled by a transfer | The gateway's fits check from telemetry plus a per-job reservation in the agent |

Accepted residuals are listed in [Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)
(the storage-computed upload hash, a compromised gateway with the opt-in on, the install-script
trust model, a slow first verification of a cold package, the WSL boot residual, the NetBird
reconcile delay on a first copy, the loader levers, a bypassing write under hardlinked installs).

#### Storage mirror: rights, threats and defences

The storage mirror ([Storage Mirror](storage-mirror.md),
[ADR-140](../09-architecture-decisions.md#adr-140--the-storage-mirror-is-a-pull-through-cache-inside-the-storage-agent-reached-through-a-local-forwarder-with-per-ai-server-read-keys-source-types-are-agent-adapters-system-setup-is-a-one-time-manual-sudo-command),
[ADR-141](../09-architecture-decisions.md#adr-141--hugging-face-and-plain-files-join-the-storage-mirror-the-mirror-answers-hugging-face-resolve-itself-files-may-be-stored-unverified-only-through-a-descriptor-gated-core-path-and-the-cache-browser-is-a-requestresult-pair-of-the-transfer-document),
[ADR-142](../09-architecture-decisions.md#adr-142--apt-and-oci-join-the-storage-mirror-apt-index-files-are-verified-against-the-stored-release-and-kept-under-their-by-hash-key-pool-files-against-a-bounded-index-of-the-held-packages-files-each-oci-source-gets-its-own-forwarder-port-from-a-gateway-assigned-offset-and-the-mirror-fetches-registry-pull-tokens-itself),
[ADR-143](../09-architecture-decisions.md#adr-143--conda-npm-and-maven-join-the-storage-mirror-npm-packuments-are-rewritten-to-a-sentinel-base-and-absolutized-per-request-maven-artifacts-are-verified-against-their-published-sidecars-conda-packages-against-a-bounded-index-of-the-held-repodata-and-prefill-reads-what-the-tools-resolved),
[ADR-144](../09-architecture-decisions.md#adr-144--storage-servers-sync-a-sources-artifacts-by-pulling-from-their-peers-over-the-storage-listener-with-the-existing-per-server-peer-keys-metadata-is-never-synced-and-sync-never-evicts))
adds these rights, all behind the `gateway:use` route gate:

- **Reads** of source types, sources, profiles and a profile's prefill runs: system scope, or a
  manager of at least one storage server (`authorizeMirrorRead`).
- **Writes** of sources and profiles, a storage server's mirror settings, an AI server's profile
  assignment and container access, and key rotation: **system scope only**, checked in the
  service (`isSystem`). A caller without it receives `403 portal.principal_forbidden` over HTTP,
  a deliberate exception like the token routes
  ([API surface](../reference/api-surface.md#authorization-refusals-across-the-portal-surface)).
- **Starting a prefill run**: system scope, or a manager of a storage server that serves one of
  the profile's sources.
- **A storage server's mirror page and its cache listings** (the cache browser): its viewers and
  managers (`authorizeStorageCatalog`, `can_manage`); **cache deletes**, by prefix or of one exact
  entry: its managers (`authorizeStorageManage`, `403 storage.manage_forbidden` for a viewer).
- **An AI server's mirror page**: whoever may view the server (`authorizeServerView`). A server
  viewer who may not read mirror sources still sees, in `setup_commands` and `oci_routes`, the
  profile's apt upstream URLs (each `base_url`) and OCI registry hosts, because the setup command
  cannot work without them: `https` URLs without credentials (a source's URL never carries
  userinfo, `checkMirrorHTTPSURL`); a source's credential reference stays out of the view.
- The portal's Mirror area is shown in system admin mode only.

| Threat | Defence |
|---|---|
| The storage server used as an open download proxy | Every read needs a key; the fetcher reaches only the source's base host and listed redirect hosts, over `https`, never a URL a client names, and never through an environment proxy |
| A manipulated file from an upstream or a peer | Every file is verified against the hash its upstream publishes (pypi's sha256, a Hugging Face file's `lfs.oid` or git blob id, an apt index file's hash in the stored release and a package file's in a held `Packages` file, an OCI blob's or manifest's digest, an npm tarball's `dist.integrity` and `dist.shasum`, a Maven artifact's published `.sha1` (else `.sha256`), a conda package's `sha256` in the held repodata); every hash a check sets must match, MD5 never counts, and SHA-1 counts only where it is what the upstream publishes; a file without one is refused (`409 mirror.integrity_unknown`); signed metadata is never rewritten, and a rewritten page keeps every hash (a Hugging Face tree page loses only `xetHash`, a Xet content address that would bypass the mirror; an npm packument changes only in its `dist.tarball` links) |
| A `files` download, whose upstream publishes no hash | **Not defended** beyond marking: what a `files` source fetches on demand is stored and served unverified (`X-OP-Mirror-Unverified: 1`) until a prefill entry names its SHA-256, which then verifies it and replaces a stored copy of another hash; only a type whose descriptor sets `unverified` can store such a file |
| A forged apt release | **Not defended by the mirror**, by design: it never verifies an apt signature and passes the release files unchanged, so each client verifies them against its own keyring (its entry's `Signed-By`, which `mirror-setup`'s twin keeps); every other apt file is bound to the release by hash. `--apt-ignore-valid-until`, the operator's choice, lifts apt's check against a stale release |
| A forged npm, conda or Maven package signature | **Not defended by the mirror**, by design: signatures are the clients' to check. An npm packument keeps `dist.signatures` unchanged and the registry's `-/npm/v1/keys` is served, so `npm audit signatures` still verifies; a Maven `.asc` is passed through unverified; conda packages carry no signature the mirror could pass on. Every file is still bound by hash to the metadata its upstream publishes |
| A registry credential reaches a foreign host | An `oci` source's credential goes as `Basic` only to the token realm, whose `https` host must be the source's base host or its `auth_host` (never a redirect host); the registry gets only the pull token, and a client never sees a challenge, a token or a redirect |
| Upstream text in an answer | Agent messages are fixed per code (the OCI error bodies too); the one exception is the Hugging Face hub's `X-Error-Message`, passed to the client's answer only, cut to 256 printable ASCII bytes, never logged or reported |
| A read key leaks to a program on the AI server | The key lives only in the agent (sealed in its document cache); the forwarder adds it, and no file or environment variable carries it |
| An AI server reads sources outside its profile | The read key's grants list only the profile's sources the storage server serves (`403 mirror.source_forbidden`) |
| The gateway alone makes a storage server go online | Effective internet needs the agent-local `mirror_allow_internet` as well |
| The gateway alone starts a forwarder or writes client files | Only under the agent-local `mirror_client`; a file whose first line is not the agent's marker (an XML comment in Maven's `settings.xml`) is never written or removed |
| The gateway changes system files on an AI server | Never: `mirror-setup` is a manual `sudo` command an operator runs (pip, uv, `/etc/environment`, apt's sources, Docker's `daemon.json`, `/etc/conda/.condarc`, `/etc/npmrc`, `/etc/maven/settings.xml`), journaled with backups that `--remove` restores; it never restarts Docker |
| Untrusted local processes or containers use the forwarder | **Not defended** beyond the read key's scope: any local process can use the loopback forwarder and its per-source OCI ports, and with container access any container on the Docker bridges |
| A prefill list as an attack vector | Prefill lists are administrator input; only plain name-based requirements, plain apt package names, image references, channel-less conda specs, npm names with a version range (no URL, path, git or alias spec) and Maven coordinates are accepted, the indexes are passed in `uv`'s environment, `apt-get`, `npm`, `micromamba` and `mvn` read their settings (which carry the run token) from private files of the run's tree and never see the token on their command line, `npm` runs with `--ignore-scripts`, `micromamba` only dry-runs, and the tools run with the storage agent's rights |
| A compromised peer storage server poisons a fill | **Not defended** beyond the peer key: a fill checks artifacts against the holder's metadata (its project page, which replaces the local one, its Hugging Face tree page, its stated SHA-256 of a files entry with its unverified mark); the holder is a storage server the administrator configured |
| A peer serves a manipulated body during sync | **Not defended** beyond the peer key and local wins: a sync pull is verified against the SHA-256 and size the peer's own index lists (the answer must state both; a body that differs fails the entry and stores nothing), and the listed unverified mark is copied, but no upstream hash is checked; a verified synced entry is then served without a later comparison. A peer can only add artifacts under keys the server does not hold, never replace an entry, and a synced entry is never read as metadata ([Storage Mirror §3.14](storage-mirror.md#314-sync-between-storage-servers), [§13](storage-mirror.md#13-netbird-and-the-trust-model)) |
| An AI server's read key on the sync routes | `403 mirror.sync_forbidden` before any source check, so the key learns nothing about the sources; only `storage` (peer) keys open `/v1/mirror-sync/`, scoped like on `/v1/mirror/`, and neither sync route ever fetches upstream |
| A peer enumerates another server's keys | **Accepted:** a peer key opens the artifact index of every source the other server serves with sync on, so storage servers can list each other's artifact keys of those sources (never metadata, never another server's read keys); only storage servers hold peer keys, and a peer key whose scope lacks a source still learns only whether it is served and syncs there |
| Sync fills a disk, or a slow peer holds the worker | Sync never evicts and never replaces: a pull starts only within 90 % of the effective store limit and with 1 GiB free on the mirror volume beyond its size, the rest stays for on-demand fetches; a pass is bounded (10 000 pulls, 200 000 listed entries, 16 failures, 10 min, 2 min per index page and per silent body). **Not defended** beyond that: an authenticated peer streaming at 64 KiB/s or more can hold the single sequential sync worker for one artifact's size divided by 64 KiB/s; a slower one is cut |

Authorization reach differs meaningfully by resource type — the following
table is the load-bearing reference for "who can actually touch this":

| Resource | `system` scope | Direct owner list | Admin-group delegation | Plain `admin` scope alone |
|---|---|---|---|---|
| AI server / application / model mapping | always authorized | `server_owners` | `server_admin_groups` + `can_manage_servers` | **not sufficient** |
| Storage server (a server carrying the `storage` role) | always authorized | `server_owners` | `server_admin_groups` + `can_manage_storage_servers` (never granted by `can_manage_servers`, and it never grants AI management) | **not sufficient** |
| Service account | always authorized | — (no owner list; see delegates) | `service_admin_groups` + `can_manage_services` (grant is Full, equivalent to a Full-Delegate) | **not sufficient** (Full-Delegate or the above required) |
| Resource group | always authorized | — (no owner list at all) | `resource_group_admin_groups` + `can_manage_resources` | **not sufficient** |
| Vendor account | **read only**, never a write | `owner_user_id` (exactly one owner) | `vendor_account_admin_groups` + `can_manage_vendor_accounts`, **by share level** (operate at `shared`; credential, assignment, delete and lowering at `full` only) | **not sufficient**, needed only to *raise* the level (and then as the owner) |
| User group (any tier) | always authorized (bypasses group-scoping) | group's own `owner_user_id` | manager flags within the group itself | **not sufficient** for a `system`-tier group |
| Project | — (no distinct check found) | `owner_user_id` (or the coupled group's *current* owner) | not narrowed by admin-groups | **sufficient** — any `admin`-scope caller may manage any project |

Projects are the one deliberate asymmetry: unlike servers, services,
resource groups, and user-groups (all narrowed to admin-group delegation),
project management was never restricted beyond the plain `admin` scope.

**Service accounts** (`services` table) are non-human principals: a bearer
token with `Kind=="service"` carries no `UserID`, only `ServiceID` and an
optional `AllowedModels` allowlist. `service_delegates` rows grant humans
rights over a service at two levels — a plain delegate (**Token-Delegate**)
can view the service and manage its API tokens; a delegate with
`can_manage_settings` (**Full-Delegate**) can additionally change its name,
status, delegate list, model allowlist, and admin-group links.
`AllowedModels` enforcement (`internal/gateway/inference_handlers.go`,
`modelAllowed`) is real, not just documentary: an empty allowlist means every
model is permitted (the default, and the only state a *user* token is ever
in — the check is skipped entirely for `Kind != "service"`), while a
non-empty allowlist is checked **after** the whole per-token model-name
resolution — override rules, generated Claude aliases, catch-all, and
unknown-model redirect alike — so
neither an override nor a redirect can ever be used to route around it. That
is the general invariant of
[Routing & Model Selection §2.1](routing-and-model-selection.md): those
settings change *which* name is requested, never *what* a token may reach.
It is also why a service token's model-valued settings are validated against the
callable models of the principal **writing** them (a delegate or an authorized
admin-group manager) — the write-time check is a usability guard, and the
allowlist still refuses the request at inference time if the two disagree. The
one narrowing is the redirect fallback, which is checked against that callable
set **intersected with the service's allowlist**, because the redirect only ever
picks a candidate the allowlist admits, so a fallback outside it would be silently
inert. The same checks run on create and on the service-token update
(`PATCH /api/portal/services/{id}/tokens/{tid}`, issue #421), which edits the
settings in place without a new secret.

**Projects** attribute usage, not access. A project has plain members
(`project_members`), assigned groups (`project_groups` — any tier, and every
active member of an assigned group counts toward project membership), or, for
a **coupled** project (`coupled_group_id`), no membership of its own at all —
its effective owner and member count are read live off the linked group on
every access, and direct membership edits are rejected
(`ErrProjectCoupled`) in favor of managing the linked group instead. The only
thing project membership gates is whether a user may attribute *their own
token* to that project (`ErrProjectNotMember` on `CreateToken`/`UpdateToken`)
— it has no effect on routing or model access.

**Resource groups** bundle AI servers (`resource_group_servers`) under one
containment root, and their `resource_group_provisions` table controls
**routing eligibility**, not deployment — which principals (user, service,
user-tier group, or admin-tier group) may be *routed to* servers in that
group. This is gated by the `resource_provisioning_enforce` system setting
(default `false`):

- **Opt-in** (`enforce=false`): a server outside every resource group remains
  usable by anyone; a server that *is* in a provisioned resource group is
  usable only by a principal provisioned into (one of) that group.
- **Deny-by-default** (`enforce=true`): a server is usable only if the
  principal is explicitly provisioned into a resource group containing it —
  everything else is denied.

Notably, this check currently has **no role bypass** — even a `system`-scope
principal is subject to the same allow/deny evaluation as anyone else; the
code marks a bypass as a deliberate future extension point, not present
behavior today. A resource group can also offer shared **vendor accounts**
(`resource_group_vendor_accounts`), but their eligibility is a separate, pure
grant that `resource_provisioning_enforce` does not govern (see **Vendor
accounts** below).

**Vendor accounts** (`vendor_accounts`) are the one resource whose authorization is
**by share level**, because the thing delegated is a credential: the owner's sealed
key or OAuth token set is sent upstream by the gateway on the owner's behalf. Each
account has exactly one owner and a `share_level` of `none` (personal, the default),
`shared` or `full`; the owner, an admin, raises it and assigns it to management groups
(`vendor_account_admin_groups`) and resource groups
(`resource_group_vendor_accounts`), and a **co-manager (CM)**, an owner or co-manager
holding `can_manage_vendor_accounts` of a management group, then acts at the level's
reach ([External Vendor Accounts §8](external-vendor-accounts.md#8-authorization-by-share-level)
has the full matrix):

| Operation | `none` | `shared` | `full` |
|---|---|---|---|
| Read (key-free) | owner, system scope | owner, CM, member (minimal view), system scope | owner, CM, member (minimal view), system scope |
| Operate: status, prefix, rename, test, model refresh, usage refresh | owner | owner, CM | owner, CM |
| Credential, management-group and resource-group assignment, delete, lowering | owner | **owner only** | owner, CM |
| Raise | owner who is an admin | owner who is an admin | nobody (already the top) |

A **subscription** account is capped at `shared` and its token-opening operate calls
(test, model refresh, usage refresh) stay owner-only even there, because they can rotate
the owner's single-use refresh token. The properties that matter for the security model:

- **System scope is read-only here and never bypasses a write**, the credential-bearing
  calls included; it is a stranger for them, because they send the owner's credential
  upstream. A plain `admin` scope is never sufficient on its own: it matters only to
  *raise* a level, and then the caller must be the **owner** and an admin **right now**
  (the token carries the admin scope **and** the user's current role is admin, so a
  token minted before a demotion stops working at once). An owner who lost the admin
  role can still lower the level.
- **Two denials, deliberately.** A caller with no business knowing the account exists
  (a stranger, system scope on a write, a co-manager without the flag) gets the
  `404 vendor_account.not_found` of an unknown id; a CM or a member (a principal that
  reads the account through a resource group), who can already see the account, gets
  `403 vendor_account.forbidden` for an operation that is not theirs, because "not found"
  would be a lie. The member's `403` is gated on exactly the read gate's disclosure
  predicate, so it reaches nobody who could not read the account. This is the one resource where a 403 is a normal
  by-level answer, in contrast to the servers above, where every object-level denial is a
  404 (`server.forbidden` is only a create or a field the caller may not set).
- **Field-level, deny-by-default PATCH**: `name`, `status`, `model_prefix` take the
  operate gate and every other field takes the credential gate, so an overlooked field
  can never fall through to the weaker gate.
- **The effective level.** While `vendor_account_sharing_enabled` is off, every gate
  reads every account as `none`: a CM is a stranger and only the owner can act. The
  switch is a pause, not an un-share, and it fails closed.
- **No credential ever reaches a delegate.** Every read DTO, the owner's, a CM's and a
  member's, carries presence booleans only; the CM-reachable operate endpoints scrub
  their results and errors of credential material; a **member**, a principal that can
  only route to the account through a resource group, gets an allowlist-built minimal
  view and cannot operate anything; and dispatch is owner-agnostic and opens the sealed
  credential only at the dispatch edge.
- **Routing eligibility is not the resource-group model above.** Shared vendor accounts
  are offered through `resource_group_vendor_accounts` and
  `resource_group_provisions`, but the grant is a **pure grant**: it does not read
  `resource_provisioning_enforce`, has no open pool (an account in no group is usable
  **only by its owner**), re-reads the live level on every resolve, **fails closed** on
  the shared arm (the owner's own accounts are always kept), and an unwired seam falls
  back to owner-only, never allow-all. It decides *reach* only: a token still *uses* a
  shared account only when its policy **names** it (`all: true` and a portal session
  whose stored chat policy is unset cover only the principal's own accounts), for a user token and a service
  token alike (both writable on create and update), and a service reaches one only through a **direct** service provision
  ([External Vendor Accounts §4.6](external-vendor-accounts.md#46-routing-to-a-shared-account-the-pure-grant),
  [§11](external-vendor-accounts.md#11-per-token-vendor-access),
  [ADR-060](../09-architecture-decisions.md#adr-060--shared-vendor-accounts-a-tiered-share-level-a-pure-routing-grant-authorization-by-level-and-a-per-account-opt-in)).

**Principal limits** (`principal_limits`; rate limit, request quota, token
quota, cost budget — each an independent threshold/period pair) apply to
exactly two principal types, `user` and `service`; there is no project- or
token-level limit row. **The two are written through different surfaces with
different gates, and neither is "HTTP-layer wiring over a service that
enforces nothing".**

- **User limits** ride one admin route, `GET/PUT
  /api/portal/admin/users/{id}/limits`. `handlePortalAdminUserLimits`
  requires the blanket `admin` scope at the HTTP layer and additionally
  narrows a non-`system` caller to its `ManageableUserIDs` set — checked once,
  before the method switch, so GET and PUT 404 identically on a target outside
  it. There is deliberately no self-service path, not even for one's own
  limits. The limit configuration stays admin-only; a principal's own standing (utilization and reset of its fullest
  quota or budget) is reported on its own `/v1/messages` and `/v1/responses` responses, see [Compatibility & Inference §9.4](compatibility-and-inference.md#94-claude-code-display-of-the-gateways-own-limits) and [§9.6](compatibility-and-inference.md#96-codex-display-of-the-gateways-own-limits). Behind that gate the two service methods differ: the **read**,
  `UserLimits(ctx, userID)`, takes no `auth.Token` and checks nothing, so its
  route's gate really is its only gate; the **write**,
  `SetUserLimits(ctx, principal, …)`, opens with `isAdmin(principal)` and
  returns `ErrPrincipalForbidden` otherwise. Both checks stand, deliberately:
  the HTTP gate is unchanged and is the only one a real request meets, and the
  in-service check is defense in depth so a future internal (non-HTTP) caller
  cannot write limits unauthorized. The check was *added* below the gate, not
  moved out of it.
- **Service limits** are not admin-gated at the HTTP layer at all. They ride
  the optional `limits` field of `POST /api/portal/services` and
  `PUT /api/portal/services/{id}`, whose handlers require only the
  `gateway:use` baseline; `CreateService`/`UpdateService` both take the
  `auth.Token` and authorize it themselves — `isSystem`, else, on create,
  managing at least one admin group, and on update `authorizeServiceSettings`
  (a full delegate of that service, or a manager of one of its admin groups).
  An unauthorized update is the usual no-existence-leak `ErrServiceNotFound`;
  an unauthorized create is `ErrServiceForbidden` (403 `service.forbidden`),
  there being no object yet to hide.
- **Vendor cost limits** ([External Vendor Accounts §5.7](external-vendor-accounts.md#57-limits))
  follow the same split, plus one surface of their own:
  - the **admin vendor budget** of a user or service is four more fields of the same
    limit configuration (`vendor_cost_budget`, `_currency`, `_period`,
    `vendor_cost_tolerance_pct`), so it rides the two surfaces above with their gates
    unchanged. The configuration is written whole, so a PUT that leaves the four fields out
    clears the budget;
  - the **per-user and total caps of a vendor account** are set by the account's owner or a
    co-manager of a `shared` or `full` account (`GET`/`PUT
    /api/portal/vendor-accounts/{id}/limits`, the operate gate of the account's price;
    [External Vendor Accounts §8.1](external-vendor-accounts.md#81-the-matrix)), not by an
    admin as such: a member who can use the account gets `403`, a stranger `404`;
  - every principal may **read** its own applicable limits
    (`GET /api/portal/me/vendor-limits`), but never set one. An account total's figures
    (spend and amount, which add up other users' spend) reach a principal only when it may
    operate the account or the owner shares usage with members; otherwise it sees the status
    and the reset. The refusal sentences name no amounts.

So the rule to carry away is the opposite of "enforces nothing internally":
every *mutating* principal-limit path re-checks its own principal inside
`portal.Service`, and only the user-limits **read** relies on its route alone.

**A principal with no limits is not merely unlimited — it is never
consulted.** `PrincipalLimiter.Admit` resolves the config once per principal
per cache window and returns *allow* the moment it is the zero
`routing.LimitConfig`, which covers both "no `principal_limits` row" (the
store reports `found=false` and the zero config is cached as that principal's
entry, so a missing row costs one read per TTL window, not one per request)
and "a row whose every field is zero". Do not read that `found` as
`configFor`'s own second return, which means something different and narrower:
a *store error*, which fails open for the single call and is deliberately
never cached, so a transient blip cannot entrench a false "no limits" verdict
for the rest of the window. No rate bucket is touched and no `UsageAggregateSince` read is
issued on that path, so zero-config is a genuine short-circuit rather than
four checks that each happen to pass — and that is what makes an all-zero PUT
the supported way to *clear* limits, a stored all-zero row being behaviorally
identical to no row. `PrincipalLimiter.Check`, the non-consuming re-check a
`/v1/realtime` session runs every minute, shares that config resolution and its
fail-open rule, and on a zero config reads no aggregate either. What the memory driver can and cannot enforce once limits
*are* set is a separate question, answered in [Telemetry, Usage Analytics &
Observability §8.4.5](telemetry-usage-observability.md#845-cost-and-currency).

#### Workload containers: threats and defences

The security summary of workload containers ([Workload Containers](workload-containers.md),
[ADR-161](../09-architecture-decisions.md#adr-161--the-agent-builds-every-container-config-itself-digests-a-local-image-policy-and-hard-refusals),
[ADR-162](../09-architecture-decisions.md#adr-162--container-urls-bearer-only-resource-group-grant-no-token-passthrough-an-own-timer-model)):

| Threat | Defence |
|---|---|
| The gateway alone makes a host run Docker containers | Impossible without the agent-local `workload_allow_docker` opt-in; without it the agent builds no workload runtime at all ([ADR-159](../09-architecture-decisions.md#adr-159--a-workload-kind-needs-both-keys-portal-enablement-and-an-agent-opt-in-probed-by-the-agent-process-itself)) |
| The gateway makes a host run an image its operator did not permit | Only digest-pinned images run, and only from a repository on the agent's file- or environment-only `workload_docker_allowed_images`, unless the operator set `workload_docker_allow_gateway_images`; refused containers read `not_permitted` |
| A container config with privileges, host namespaces, devices, host mounts or no limits | The agent builds the create body itself from a fixed set of fields; its config type has no field for privileges, capabilities, devices, namespaces or binds; it always sets a memory limit with no extra swap, a PIDs limit of 512 and `no-new-privileges`, uses the container's own bridge network and publishes the port on `127.0.0.1` only; a daemon that cannot enforce a limit makes the start fail (`limits_unsupported`) |
| A container or the agent touches containers it did not create | Adoption, sweeps and removals act only on containers labelled `op.workload=1`; image garbage collection removes only images this runtime pulled |
| A portal session reaches a container, so a container runs script under the portal origin with the user's cookie | The container URL takes API bearer tokens only (`gateway:use` or `llm:invoke`); the session cookie, the internal loopback pair and system scope give no access |
| A container learns the caller's credential | The gateway removes `Authorization`, `Cookie`, `Proxy-Authorization` and every `X-OP-*` header and sends the per-server router token instead; the router removes that too |
| A container sets origin-wide state on the gateway origin (cookies, HSTS, service workers, site-data clearing) | The gateway drops `Set-Cookie`, `Clear-Site-Data`, `Strict-Transport-Security`, `Service-Worker-Allowed` and every `X-OP-*` header and adds `X-Content-Type-Options: nosniff` |
| A container serves active content under the gateway origin | `Content-Security-Policy: sandbox` is added to every response **without a CSP of its own**. **Residual:** any container-supplied `Content-Security-Policy` replaces the sandbox policy for that response entirely; the gateway neither merges nor checks it, so a container that sends a permissive CSP serves unsandboxed content under the gateway origin. Interim `1xx` responses (`103 Early Hints`) pass both hops unfiltered |
| A container forges a router answer (for example a `401` that reads as a token problem) | Both the router and the gateway drop every `X-OP-*` header of a container response, so only the router can set `X-OP-Router-Error`; the gateway keeps only known codes |
| Someone other than the gateway calls the router | Every router request needs the per-server router token (32 random bytes, sealed in the store and in the agent's cache, rotatable, compared in constant time); the router port is open in the NetBird policy only while the role, the `docker` kind and the agent's `workload_docker` declaration all hold |
| The router token crosses a network in clear | TLS with the agent's leaf, verified against the gateway's CA; plaintext only when both ends are loopback or both inside the NetBird mesh. In the first-leaf window the gateway dials TLS while the agent still speaks plaintext, and the request fails closed (`503`, `agent_offline`) |
| A caller reaches a container they were not given | The grant is the workload right on the container's server, or provisioning into a resource group the container is linked into; checked on every request and re-checked every 60 s on long responses and WebSocket sessions (token revoked, scope lost, grant removed or module off end the session; a store error fails closed); refusals and unknown slugs are the same `404` |
| A client spoofs its address towards a container | `X-Forwarded-For` keeps the incoming entries and appends the gateway's peer address, so the leftmost entries are client-controlled; only the entries the edge and the gateway appended are trustworthy. The `container access` line records no client address; the generic debug-level `http request` line (every request, the portal Logs view) records the decoded path including the container path remainder (never the query string) and the connection's peer address |
| Path tricks reach another container or the router's own routes | The container URL is dispatched before path cleaning, the slug is validated, and the outbound path is `/c/<container id>` plus the remainder; the router splits the id off before unescaping |
| A secret leaks | Sealed in `workload_container_secrets` and for the registry credential in `workload_containers`, never in a DTO, a log line or an error; sealed `sealed:v1:` in the agent's cache (a cache with any unopenable value is discarded whole); masked in the container log before it leaves the agent. **Residual:** secrets reach the container as environment variables, so `docker inspect` shows them to anyone in the `docker` group |
| Container traffic hides from the audit trail | One `container access` log line per request or session (principal, token id, container, method, status, bytes, duration), never the path remainder, query, headers, body or client address. The generic debug-level `http request` line still records the decoded path (with the remainder, never the query string) and the peer address |
| The gateway alone makes a host run VMs, or turns a VM definition into a container | Impossible without the agent-local `workload_allow_qemu`; a VM entry is sent only to an agent that declares `workload_vm`, and an entry whose backend is missing is refused, never run on the other one; `workload_require_vm` and the `vm only` policy refuse container entries ([Workload Containers §14.1](workload-containers.md#141-the-isolation-setting-and-the-effective-isolation)) |
| A VM workload escapes to the host | It runs under a guest kernel in a KVM VM with no device but its virtio disk, NIC, shares, vsock and a serial console; the rootfs is a read-only disk, the shares are only its volume and area directories (a preparation VM's only share is the layer blobs of the image it prepares), the network (passt) has no inbound ports and no route to the host's loopback, and the host side (QEMU, virtiofsd, passt) runs as the agent's unprivileged user. **Residual:** a QEMU, KVM or virtiofsd flaw; virtiofsd runs without its own sandbox ([Workload Containers §14](workload-containers.md#14-vm-isolation)) |
| A hostile image attacks the host while it is unpacked | The layers are unpacked inside a preparation VM, never on the host; the agent pulls only digest-pinned images, checks every blob against its digest, and opens only the resulting ext4 file as a disk ([ADR-193](../09-architecture-decisions.md#adr-193--the-agent-pulls-oci-images-itself-and-builds-each-images-rootfs-in-a-preparation-vm)) |
| A tampered guest kernel or init boots | The agent verifies the installed bundle against SHA-256 hashes compiled into its own binary on every probe and refuses to boot another (`guest_mismatch`); a development build carries no hashes and boots none ([Workload Containers §14.4](workload-containers.md#144-the-guest-bundle)) |
| **Residual:** the `docker` group is root-equivalent | **Accepted by the operator with `workload_allow_docker`.** The agent's refusals bind only the agent; anyone with access to the daemon socket can start a privileged container. Rootless Docker or Podman with delegated cgroup v2 controllers is the safer option ([Workload Containers §10](workload-containers.md#10-operator-notes)) |

## 13. Secrets at rest

Every secret the gateway must be able to *read back* (as opposed to a
password or token secret, which is only ever hashed) — the application
upstream API token, the SMTP password, the NetBird admin token, and TOTP
secrets — is sealed with the same envelope convention
(`internal/capture/secret.go`, reimplemented locally in a couple of packages
against their own cipher field but byte-for-byte identical):

```
SealSecret(cipher, volatile, plaintext):
    "" if plaintext == ""
    "enc:" + base64(AES-256-GCM seal)   if a cipher is configured
    "plain:" + plaintext                if no cipher AND the store is volatile (in-memory)
    ErrKeyRequired                      if no cipher AND the store is disk-backed
```

The `plain:` fallback exists purely for the in-memory driver used in
development/tests/e2e — it is never written to disk, and disappears when the
process exits. The important fail-closed property is the third case: a
**disk**-backed store with no encryption key configured refuses to persist
the secret at all, rather than silently writing plaintext to a file that
outlives the process. Reading (`OpenSecret`) mirrors this — an unrecognized
prefix is treated as "key required," never as a chance to leak a possibly
corrupt raw value.

**Two independent keys, deliberately not shared.**
`OP_AI_GATEWAY_CAPTURE_ENCRYPTION_KEY` seals payload captures, chat
transcripts, chat binary payloads (the stored images, §13.1), the SMTP
password, the NetBird admin token, and TOTP secrets.
`OP_AI_GATEWAY_CERT_ENCRYPTION_KEY` seals every certificate private key (leaf
keys, the ACME account key, the internal CA key — see
[Certificates & TLS](certificates-tls.md)) and *only* those — there is
deliberately no fallback from the certificate cipher to the capture cipher.
Both are built into an identical AES-256-GCM `capture.Cipher` via
`capture.New`, but the gateway logs a startup warning (never a hard failure)
if the two are ever set to the same value, since that silently defeats the
whole point of scoping and rotating certificate keys independently from
captures.

**Never round-tripped to the client.** Once a secret is sealed, the read-back
API for its owning resource exposes only a boolean presence flag, never the
value (nor even a masked form of it) — e.g. `smtp_password_set`,
`netbird_token_set`, `api_token_set` (an application's upstream API token),
`otlp_endpoint_set`. A settings PATCH/PUT either omits the field (leave
unchanged) or supplies a fresh plaintext value to reseal; there is no read-
modify-write of an existing secret through the API.

Bearer secrets and password credentials follow the *other* pattern described
in [§3](#3-portal-sessions-and-csrf)/[§4](#4-bearer-api-tokens): they are
one-way hashed (`SHA-256` for token/session secrets, bcrypt for passwords),
never sealed for later retrieval, because the gateway never needs to read
them back — only to compare a freshly hashed presented value.

**The MCP signing key.** The ES256 private key the gateway signs the per-server JWTs of its
container MCP servers with is sealed by the same envelope (`mcp_signing_keys.private_key`, capture
cipher) and rotated every 90 days; the public half is published as a JWKS and the admin list route
returns no key material ([MCP Gateway §14.4](mcp-gateway.md#144-the-per-server-jwt)). On a disk store
without the capture key the first key cannot be created (`ErrKeyRequired`), so a `jwt` container is
not emitted.

### 13.1 Chat binary payloads: a sealed store, ownership on read, a hardened serving URL

A portal chat's binary payloads (generated and uploaded images, a speech reply's
WAV, a transcription run's **input** audio clip, and a tool's binary result of any
type) are **not** inside the sealed
transcript: each is a row of `chat_blobs`, and the
transcript's `image_url.url` (`audio_url.url` for a speech WAV or a transcription clip,
`file.url` for a tool's file)
is the gateway path `/api/portal/chat-blobs/{id}`
([ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs),
[ADR-064](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn),
[ADR-056](../09-architecture-decisions.md#adr-056--chat-binary-payloads-live-in-an-owner-scoped-sealed-chat_blobs-store-and-the-transcript-references-them-by-gateway-url),
[ADR-196](../09-architecture-decisions.md#adr-196--binary-tool-data-travels-as-chat-bound-file-references),
[Data Model](../reference/data-model.md#portal-chat)).

- **Sealed with the same key, no new secret.** The decoded bytes are sealed with
  the capture cipher exactly as the transcript is (`nonce‖AES-256-GCM`,
  `KeyVersion` 1, no gzip), or held plain with `KeyVersion` 0 on the volatile
  RAM store, which never reaches disk. The persistent chat store is selected only
  when the cipher is configured (otherwise chats and their images live in the
  volatile RAM store), so the at-rest guarantee for an image is the one it had
  inline. The
  `content_type` and `byte_len` columns are plaintext metadata so ownership and
  type checks never decrypt.
- **Ownership is derived and checked on read.** A blob has no owner column: its
  owner is its chat's owner (`chat_id → chats.user_id`), so it cannot disagree
  with the chat and the delete cascade from users reaches it through `chats`.
  `GET /api/portal/chat-blobs/{id}` decides authorization on the **blob**, with
  two metadata-only lookups before any bytes are read or decrypted, never on a
  transcript that mentions it: a transcript can carry any id (create and a bare
  autosave store the URLs they are given), so a chat that merely references
  another user's id grants nothing. A missing, foreign, deleted, evicted or
  non-servable blob is one answer, `404 portal.chat_blob_not_found`, with no
  existence leak; a store or cipher failure is `500 portal.chat_blob_failed`,
  never a 404. The same rule holds on the write and resolve paths: a gateway
  URL in request-supplied content must reference a blob **the chat holds**
  (`images.blob_not_owned`), and the resolution that feeds a run's upstream is
  scoped to the chat inside the query, so a grafted foreign id never resolves
  to bytes ([API Compatibility & Inference
  §12](compatibility-and-inference.md#12-in-portal-chat-playground)).
- **Deleting a blob is addressed by answer, never by blob id, and inherits the same
  ownership.** The two audio-lifecycle routes
  ([ADR-071](../09-architecture-decisions.md#adr-071--audio-answer-lifecycle-a-per-chat-retention-knob-keep-all-keep-the-last-n-or-do-not-store-one-atomic-delete-that-leaves-an-audio_removed-marker-a-lazy-and-a-confirmed-retroactive-prune-a-manual-per-answer-delete-and-live-mute-and-abort-with-no-migration-and-no-agent-bump))
  take a chat id and a message id (or a count), never a blob id: which `chat_blobs` rows go is
  computed server-side from the **owner's own stored document**, and the store's delete is
  `chat_id = ? and id in (…)`, so a stale or hostile client cannot name another chat's blob,
  and a grafted id in a transcript deletes nothing of anyone else's. A missing chat, another
  owner's chat and an unknown message id are one `404 portal.chat_not_found` (no existence
  leak), the standard portal auth applies (a session cookie also needs the CSRF header), and a
  live run for the chat refuses them with `409 portal.chat_run_active`.
- **The content type is attacker-influenced, so what may render inline is allow-listed.** It
  originates in a client's `data:` URL and becomes the `Content-Type` of a
  same-origin, cookie-authenticated, navigable URL, which is the classic
  stored-XSS shape. Only `image/png`, `image/jpeg`, `image/webp` and `image/gif`
  (in an `image_url` part) and the audio types in an `audio_url` part — `audio/wav`
  (the one type a speech reply is normalised to, and the one type the portal's
  transcription composer produces, since it converts every clip to WAV) plus the broader
  input family `audio/webm`, `audio/mpeg`, `audio/mp4` and `audio/ogg`, which stays
  allow-listed on purpose (the store is payload-type-agnostic, so it is harmless
  forward compatibility, [ADR-064 (e)](../09-architecture-decisions.md#adr-064--transcription-in-the-portal-chat-is-the-fourth-run-kind-the-model-is-the-affordance-the-audio-input-lives-in-chat_blobs-and-is-relayed-multipart-over-loopback-and-the-reply-is-the-ordinary-text-turn)); a part kind takes only its own media family, so
  audio cannot be filed as a picture — are the only types **shown inline**. A `file`
  content part (`{"type":"file","file":{url,name,mime_type,size}}`) holds **any** type
  (`text/html` and `image/svg+xml` included), vetted only for syntax at store time: a
  single `type/subtype` with no parameter and no `*`, else
  `400 images.blob_type_unsupported` (a non-standard base64 form is refused too). The
  type is stored as given and served exactly as stored (an empty one as
  `application/octet-stream`), and the **disposition is decided at serve time**:
  `inline` only when the stored type is an exact match of the nine allow-listed
  strings (`portal.InlineChatBlobType`), `attachment` for every other type, including
  another spelling of a listed one (`IMAGE/PNG`, `image/png; x=1`), so an HTML or SVG
  body fetched by a tool and opened from its chip is a download and never runs in the
  portal's origin.
- **The response is locked down.** `X-Content-Type-Options: nosniff`,
  `Content-Security-Policy: default-src 'none'`, `Content-Disposition: inline` for the
  allow-listed image and audio types and `attachment` for every other type (an `<img>`
  renders an inline one; a navigation to a download cannot execute anything). The
  `attachment` carries **no `filename`**: a blob row has no name column (the name lives
  in the transcript's `file` part, or only in an agent's reference line), so opening the
  URL directly saves the file as its id. The portal's chip names the download itself
  (`downloadBinary` with the part's name, else the id and the served type's extension).
  Every answer carries `Cache-Control: private, no-store`: the id is immutable, but the bytes are
  decrypted and private, so they are not parked in a browser's disk cache. The body is
  written whole with a `Content-Length` and the handler answers **no `Range` request**
  (it does not go through `http.ServeContent`), which an `<img>` does not need and an
  audio player on Safari and iOS likely does; the portal's `AudioTurn` therefore fetches the
  blob once and plays an object URL it revokes on unmount, rather than pointing
  `<audio>` at this URL.
- **The client's fetch guard is a literal prefix (a hardening note).** The audio
  player's fetch and the image and audio download share `isFetchableUrl`
  (`downloadBinary.ts`), which accepts a URL from a persisted transcript only when it
  starts with `/api/portal/chat-blobs/`. That names no host, since `//host/x`, `/\host/x`
  and every absolute URL fail the prefix, but it does not normalise path segments, so a
  stored `/api/portal/chat-blobs/../…` would resolve to another path **on the same
  origin**. It stays a relative, same-origin `GET` carrying the user's own cookie, the
  planted URL needs write access to that user's own transcript, and the response only ever
  reaches an object URL that is played or a download saved under an allow-listed
  extension: not SSRF and not a cross-user read. Tightening it to the exact blob-id shape
  is a deferred hardening, and no code changes with
  [ADR-063](../09-architecture-decisions.md#adr-063--speech-in-the-portal-chat-is-a-third-run-kind-the-model-is-the-affordance-the-run-reuses-the-speech-endpoint-over-loopback-and-the-wav-lives-in-chat_blobs) (d).
- **Standard portal auth, with a passive cookie check, deliberately.** The
  route is guarded like any portal read (`requireWebScopeNoTouch` →
  `authenticateWebSession`): the internal loopback principal first, else the
  session cookie, else a bearer token, with scope `gateway:use` (`401` without a
  valid credential, `403 auth.insufficient_scope` without the scope). The
  per-blob ownership check above applies whatever the principal, so a loopback
  or foreign principal simply owns no blob and gets the `404`. The cookie leg
  uses `ResolveSessionDetailNoTouch`: the same validation as §3 (known secret,
  absolute and idle expiry, active user), but no `TouchSession` write, so an
  `<img>` load does not extend the idle window. A chat of N images opens N of
  these in parallel and a write each would stampede the connection pool;
  skipping it is sound because the chat load that issued them already refreshed
  the session, and a passive fetch must not be able to keep a session alive on
  its own. Everything interactive keeps the touching variant. The route is
  **not** an inference endpoint, and `GET` only (`405` otherwise).

## 14. Capture redaction of sensitive headers

Payload capture (opt-in per token via `LogCommunication`, or forced globally
by the `capture_override` system setting; **never for a portal chat**, see below) stores the request/response
exchange for later review in the portal. Before anything is persisted,
`internal/gateway/capture.go` redacts the **request** headers most likely to
carry a live credential — matched case-insensitively since `net/http`
canonicalizes header casing:

**Portal chats are never captured** ([ADR-183](../09-architecture-decisions.md#adr-183--portal-chats-are-never-captured)).
`capturingEnabled` refuses a `PortalChat` principal first, whatever the token flag, the override or the global
switch say: a portal session, the run token of an agent session started from the portal, and the run token of an
agent session bound to a chat whose workload server syncs file areas (`area_sync`), since its model reads files an
admin was never given. Bearer and API-token
callers of the same endpoints, and service tokens, keep their capture rules. The loopback header
`X-OP-Portal-Chat` counts only with the internal secret and is blanked by nginx. The per-user chat
`log_communication` option is ignored (reset by migration 161). Usage metadata is still recorded
([File Areas §11](file-areas.md#11-captures)).

**The admin sees file-area metadata only.** `GET /api/admin/files/areas` returns owners (with a project's or user's
name), scope, storage servers, sizes, retention, quotas and timestamps, never a chat or group title, a file name or
content. The only other admin access is to the areas of **workload volumes**: snapshot marks, restore and lease
break ([§18](#18-file-areas-projects-and-agent-grants),
[File Areas §19](file-areas.md#19-restore-lease-break-and-moving-a-container)).

| Header | Why it is redacted |
|---|---|
| `Authorization` | bearer token secret |
| `Cookie` | session secret |
| `X-OP-CSRF` | CSRF token |
| `X-OP-Run-As-Token` | run-as token selector |
| `x-api-key` | native Anthropic vendor-account credential (the header it travels in on the translated upstream request), and the gateway token itself on an inbound Anthropic-protocol request that authenticates with it |
| `x-goog-api-key` | native Gemini vendor-account credential (the header it travels in on the translated upstream request) |

Each matched header's value is replaced with the literal marker
`[redacted]`; the header *name* is kept so the capture viewer can still show
that the header was present. Response headers are stored verbatim (a
response never carries an inbound credential), with one exception: on the translate path a
vendor account's `anthropic-ratelimit-unified-*` headers, its Codex `x-codex-*` rate-limit family and
`anthropic-organization-id` are dropped from the captured upstream response headers unless the principal
is entitled to that account's figures (capture redaction is entitlement-based and does not depend on the token's
`send_usage_limits`) ([Claude Code usage-limit
display](compatibility-and-inference.md#93-claude-code-usage-limit-display), [Codex usage-limit
display](compatibility-and-inference.md#95-codex-usage-limit-display)). On the **translate** path —
where the gateway rewrites a client request into a different upstream
protocol (e.g. Anthropic-shaped in, Chat-Completions-shaped out) — the
translated *upstream* request headers are redacted with the exact same list,
so an upstream API key injected by the gateway itself never leaks into a
capture either; native passthrough has no separate translated headers to
redact because **nothing upstream-side is captured on that path at all** —
neither the per-application upstream credential (carried on the request context
by `upstreamAuthCtx`, and set on the outgoing request by the provider layer's
`applyUpstreamAuth`) nor the upstream request body. The operative guarantee is
therefore stronger than a redaction rule, and it is worth being precise about
what it is not: a
native-passthrough capture holds the **client's** bytes, which are not the
upstream's. They differ whenever the model rewrite fires (it re-serializes the
object, reordering keys and HTML-escaping `<>&`) and, since the Responses
live-timings opt-in, whenever the gateway adds `timings_per_token` to a
streaming `/v1/responses` body. That divergence is recorded in the request log
rather than closed in the capture
([Telemetry, Usage & Observability
§8.4.3](telemetry-usage-observability.md#843-running-connections-active-requests)).

Bodies are independently size-capped: `OP_AI_GATEWAY_CAPTURE_MAX_BYTES`
(default 1 MiB) truncates each individual captured request/response body
(a `truncated` flag is stored alongside), while
`OP_AI_GATEWAY_CAPTURE_MEMORY_MAX_BYTES` (default 64 MiB) is a separate,
unrelated ceiling on the *total* size of the in-memory capture/chat store
used only by the `memory` storage driver.

A `multipart/form-data` **request** body — an image edit,
`POST /v1/images/edits`, or an audio transcription, `POST /v1/audio/transcriptions` —
is binary and is not stored as bytes: the
envelope holds the body as a string that is then JSON-marshalled, which
would turn every invalid UTF-8 byte into U+FFFD and clip a file mid-way.
The stored request body is instead a JSON summary
(`buildCaptureEnvelope` → `summarizeMultipartBody`,
`internal/gateway/capture_multipart.go`) of the form: each part's name,
file name, content type and size; the **value** of each text field (the
prompt, the model, the `<sd_cpp_extra_args>` block), cut on a rune boundary
to the same `OP_AI_GATEWAY_CAPTURE_MAX_BYTES` budget (`truncated` is set
when it bites); and `"redacted": true` in place of the content of every
file part — the source image(s), the mask and the uploaded audio are never captured, and a part
that merely *claims* to be a text field but is not valid UTF-8 is redacted
too. It fails closed: a body whose Content-Type names no boundary, or that
breaks off part-way, is summarised with an `error` and the parts read so
far, never stored raw. Header redaction is unchanged, and the captured
request is still the **client's** form, not the rebuilt one the upstream was
sent (a mask conversion, a model-name rewrite, or the removal of an empty `file` part
from a transcription changes the latter).

A binary **response** body is treated the same way, on the response side. A speech
relay's `audio/wav` clip would be stored as a string that `json.Marshal` rewrites to
valid UTF-8 (every invalid byte becomes U+FFFD) and the cap clips mid-file, and
megabytes of it would bloat every capture for nothing the viewer could show. So when
the **response's own `Content-Type`** is `audio/*` (any case, with or without
parameters), `captureResponseBody` stores a small JSON summary in place of the body:
its `content_type`, its `size` (the number of bytes the relay actually wrote, counted by
the copier, not the length of the bounded tee buffer, which stops at the cap and would
record any longer clip as the cap), `"redacted": true` (so a reader does not take the
summary for the body), and the upstream's metering headers: audio.cpp's `X-AudioCPP-*`
family and the PCM format headers `X-Sample-Rate`, `X-Channels` and `X-Bit-Depth`,
which an `sglang_omni` stream states and may be billed by
([ADR-103](../09-architecture-decisions.md#adr-103--sglang-and-sglang-omni-runtime-spec-types-duration-fallbacks-for-non-audiocpp-audio-and-inline-only-media-for-sglang-omni)), so
such a bill can be audited from the capture. Those headers are the upstream's: the relay does not forward them to the client, so the
client headers the capture holds carry none of them, and they reach the summary
through their own field at the relay's terminal step. `truncated` is not set, since
nothing was cut off. The gate is the response's type, **not the request flavor** (bar the 2xx backstop below): a
speech request whose upstream answered an error (`application/json`) is stored like
any other JSON body, and so is every other response. The request side is untouched:
the speech request JSON, which carries the `input` text the opt-in exists to capture,
is stored as usual. One backstop sits behind the type test: `proxyNative` relays a
missing upstream `Content-Type` as `application/json`, so a 2xx response of the speech
flavor is treated as binary whatever its type says (`isBinarySpeechResponse`: the
flavor and a 2xx status), and only an error answer is decided by its `Content-Type`
alone. A one-shot `pcm` answer ([ADR-069](../09-architecture-decisions.md#adr-069--non-stream-speech-pcm-is-a-wav-header-strip-not-a-transcode-the-gateway-relays-the-data-chunk-of-a-16-bit-mono-wav-as-headerless-pcm-refuses-any-other-clip-after-synthesis-and-leaves-mp3opusflacaac-to-264): the upstream
WAV's `data` chunk, `application/octet-stream`) is not `audio/*` either, so it is redacted
through this same backstop and its PCM never reaches the capture; the non-stream relay needs
no endpoint stamp for that. That backstop is keyed on the flavor, which transcription shares, so it needs
the endpoint carve-out described next, and the carve-out's dependence on a stamp is the
residual that is accepted and recorded
([ADR-061](../09-architecture-decisions.md#adr-061--speech-is-the-second-endpoint-on-the-capability-gate-a-distinct-speech-capability-a-coarse-openai_audio-flavor-the-audio_cpp-kind-and-a-binary-relay-that-serves-wav-only),
[Risks §11.4](../11-risks-and-technical-debt.md#114-deliberate-design-acceptances)).

**A STREAMED speech response is captured as the same redacted summary, whatever its framing**
([ADR-068](../09-architecture-decisions.md#adr-068--streaming-speech-synthesis-the-gateway-relays-the-pcm-stream-of-a-streaming-model-meters-it-from-the-bytes-it-relayed-audio_bytes-or-audio_second-over-a-benchmark-learned-byte-rate-and-the-portal-composer-plays-it-as-it-arrives), issue #263). With a `mode=streaming` model the relay answers an event
stream (`text/event-stream`: base64 PCM frames) or raw PCM (`application/octet-stream`), and
neither is text a reader of the capture could use, so the capture is **not** assembled the way a
streamed transcription's is: the response body is the `{content_type, size, redacted: true}`
summary, the `size` being the bytes the copier wrote, with no tee of the event text at all (the
copier is handed no capture buffer for a streamed speech call). Because the stream's
`Content-Type` is not `audio/*`, the summary's type test alone would store the event text, so the
capture's `Endpoint` is **stamped as speech** (`speechStreamScan.stampCapture`) and the
`isBinarySpeechResponse` backstop (the speech flavor, an endpoint other than transcription and a
2xx status) redacts it: the stamp is what makes the decision explicit, and the backstop's
negative carve-out means a missing stamp still redacts rather than leaks. The request side is
unchanged (the speech JSON, with the `input` text, is stored as usual).

**A transcription is the opposite case on the response side, and its transcript is
output-sensitive.** `POST /v1/audio/transcriptions` shares speech's `openai_audio`
flavor, and the backstop behind the `audio/*` test, `isBinarySpeechResponse`, was keyed on
that flavor plus a 2xx status, which would have stored **every** transcript as a redacted
metadata stub. The capture input therefore carries the **endpoint** (`captureInput.Endpoint`,
stamped by the transcription success relay) and the backstop skips a transcription (the plain route and its one-shot
`/details` route alike, `isTranscriptionEndpoint`; the details document adds the **speaker turns**, which are the same
spoken content and are stored under the same opt-in and cap). The
carve-out is negative, so a speech capture built without an endpoint stays redacted: the
way it can fail is a transcript lost to a summary, never a WAV in the envelope. The
response is the JSON document `{"text", "timing"}`, and it is stored **like any other
response body** under the opt-in: no transcription-specific redaction applies, the
`truncated` flag and the capture cap apply (a long transcript is stored clipped while the
client receives all of it), and the sealing at rest described below applies. What
the operator should know is that **the transcript is the user's spoken content**: with
capture on (a token's `LogCommunication`, or `capture_override`), what was said in
the audio is stored as text in the capture envelope (sealed at rest when a capture cipher
is configured) and is readable by whoever may read captures, even though the audio itself
never is. The upload side is the multipart
rule above: the model, language and prompt fields are kept, the `file` part is
`redacted`, and the captured request is the client's form
([ADR-062](../09-architecture-decisions.md#adr-062--transcription-is-multipart-in-and-json-out-on-the-shared-openai_audio-flavor-a-distinct-transcription-capability-billing-read-from-the-response-body-and-every-divergence-from-speech-keyed-on-the-endpoint)).

**A STREAMED transcription is captured the same way, from the assembled transcript.** When
the gateway relays audio.cpp's SSE instead of a buffered JSON body (a `mode=streaming` model,
[ADR-065](../09-architecture-decisions.md#adr-065--streaming-transcription-the-gateway-relays-the-sse-for-a-streaming-model-gated-by-a-transcription_streaming-verdict-with-a-retry-buffered-on-500-safety-net-bills-the-streamed-call-from-the-wav-header-and-the-portal-chat-run-streams-the-transcript)),
the captured response body is the transcript **assembled from the `transcript.text.delta`
events**, not the raw event stream, stored as an ordinary text body under the opt-in,
**capped and sealed** exactly like the buffered transcript, and the multipart request is
captured as above (the `file` part redacted). The endpoint stamp still matters, and more
so: an `event-stream` body would otherwise be caught by the `isBinarySpeechResponse`
backstop (the shared `openai_audio` flavor and a 2xx status) and stored as a redacted binary
stub rather than the text it is, so `captureInput.Endpoint` is stamped on the streaming
success relay as well. The same operator caution holds — with capture on, the transcript
(the user's spoken content) is stored as readable text, even though the audio never is.

The resulting envelope is gzip-compressed, then — following the scheme in
[§13](#13-secrets-at-rest) — sealed with the capture cipher when one is
configured (`KeyVersion` 1), or stored as plain gzip bytes when running the
volatile in-memory fallback with no cipher configured (`KeyVersion` 0, RAM
only, never written to disk in that mode either).

## 15. Security-relevant request limits

**Control-plane body cap.** Every Portal/Admin/System JSON body is read
through `http.MaxBytesReader` capped at exactly 1 MiB
(`maxJSONBodyBytes = 1 << 20`, `internal/gateway/server.go`) — an oversized
body gets `413` before JSON decoding is even attempted.

**The chat documents are the exception.** `POST /api/portal/chats`,
`PUT /api/portal/chats/{id}` and `POST /api/portal/chats/{id}/runs` read at
`portal.MaxChatRequestBytes` (5 MiB: the 4 MiB content cap plus the JSON
envelope) and answer the same `413 request.body_too_large` over it; the
service then enforces the content cap itself (`400 portal.chat_too_large`).

**Two server-side bounds replaced the old shared image budget.** With images
out of the 4 MiB document, `MaxChatBlobBytes`
(`OP_AI_GATEWAY_MAX_CHAT_BLOB_BYTES`, default 20 MiB) caps one stored payload
(`400 images.blob_too_large`) and `MaxRunHistoryBytes`
(`OP_AI_GATEWAY_MAX_RUN_HISTORY_BYTES`, default 32 MiB decoded, counted per
occurrence) caps the stored-image bytes one run's upstream request carries
(`400 portal.chat_run_history_too_large`, before the turn is stored). The text
document cap and the 5 MiB request cap are unchanged.

**Inference bodies are intentionally uncapped.** `/v1/chat/completions`,
`/v1/responses`, `/v1/messages`, `/v1/messages/count_tokens`,
`/v1/images/generations` and `/v1/audio/speech` read their body with no
`MaxBytesReader` limit at all,
matching the reality that a chat/completions request can legitimately carry
large base64-encoded image data. The body is still fully buffered into memory — "uncapped" means no
*size* ceiling, not streamed processing. The two exceptions are the multipart
endpoints. `/v1/images/edits`: its `multipart/form-data` body is held whole and capped by
`OP_AI_GATEWAY_MAX_IMAGE_EDIT_BODY_BYTES` (default 32 MiB, `413
request.body_too_large`), and re-checked against the agent router's own 32 MiB
after the gateway has prepared it. `/v1/audio/transcriptions` is capped the same way
by its own `OP_AI_GATEWAY_MAX_AUDIO_TRANSCRIPTION_BODY_BYTES`, and the same value also
bounds the response the relay buffers to read its trailing billing field, so a 2xx response
over it is refused 502 `transcription.upstream_error` instead of being clipped
([ADR-009](../09-architecture-decisions.md#adr-009--no-body-size-cap-on-inference-1-mib-on-control-plane)).

**Streaming idle watchdog.** A streamed inference response
(`OP_AI_GATEWAY_STREAM_IDLE_TIMEOUT`, default 120s; `0` disables it and
leaves the stream bounded only by client disconnect) is guarded by a
`time.AfterFunc` timer that is reset on every event received from upstream.
If upstream stalls for longer than the idle window with no new event, the
timer fires, cancels the request context, and unwinds the stream cleanly.
Independently, before every SSE chunk is written to the client, the gateway
arms a matching per-write deadline via `http.NewResponseController`, so a
dead/slow *client* connection is caught even between idle-timer resets.

**Lifted deadlines.** Because inference bodies and streams are meant to run
far longer than a typical control-plane request, every inference handler
first clears the HTTP server's own connection-level `ReadTimeout`/
`WriteTimeout` (both 30s by default) for that response
(`liftInferenceDeadlines`), before the stream-specific idle watchdog above
re-imposes its own, purpose-built bound on top. A non-streaming inference
response is left with no write deadline at all — it is bounded only by the
upstream call's own timeout.

**The admin price-list fetch reaches internal hosts.** `POST /api/system/price-list/load`
fetches the URL in the system setting `pricing_source_url`, private and loopback hosts
included (http or https only, at most 20 MB and 30 s); link-local targets (among them the
cloud metadata address `169.254.169.254`), unspecified and multicast ones are refused on the
resolved address of every connection, redirects included. Only a system admin can set that URL or trigger the
load, and the error echoes only the HTTP status of a non-2xx response or the transport
error, never the response body (a 2xx body that is no price list yields the JSON parse
error, which names at most the offending character) ([External Vendor Accounts §5.6](external-vendor-accounts.md#56-cost-price-table-and-api-equivalent)).

## 16. OAuth authorization server (MCP only)

The gateway is an OAuth 2.1 authorization server for exactly one purpose: letting an MCP client that
knows only the `/mcp` URL log a user in through the browser ([MCP Gateway §17](mcp-gateway.md#17-oauth-browser-login-for-mcp-clients)).
It is not an identity provider and not a general login method.

- **Surface.** Discovery documents (RFC 9728, RFC 8414) and client registration are public and
  unauthenticated by design; they publish no secrets. With the MCP module off the authorization
  server answers `404` like `/mcp`, and its consent routes (`/api/portal/oauth/requests/*`) answer
  `409 mcp.module_disabled`; only revocation, the grant lists (`/api/portal/me/oauth-grants`, a
  token's `/oauth-grants`) and the portal's Disconnect stay, so a switched-off module exposes no unauthenticated write or fetch. Everything they name is built from the one
  fixed public base URL (`OP_AI_GATEWAY_PUBLIC_URL`), never from a request header, and they answer
  `409 mcp.public_url_required` while it is unset.
- **Clients are public.** No client secret exists. PKCE `S256` is the only method. A client is a
  client ID metadata document (fetched only through `safefetch`: public addresses, 5 s, 64 KiB, no
  redirects; at most 30 fetches per client IP per hour, one at a time per URL, and a fetched
  document costs no row until a consent persists the client; the gateway's own listen addresses are
  refused as for `web_fetch`) or a dynamic registration (20 per hour per client IP, IPv6 limited per
  /64, and 200 valid registrations per hour from all addresses together; that ceiling bounds
  `oauth_clients` at the price of a lockout lever, since a handful of IPv6 /64s can use it up and refuse
  new dynamic registrations for an hour, but not existing clients, grants or metadata-document clients,
  and a trip logs the Warn line `oauth: dynamic client registration ceiling reached`). The client IP is the peer address, or, behind the bundled
  nginx, the `X-Forwarded-For` entry `OP_AI_GATEWAY_TRUSTED_PROXY_HOPS` positions from the right
  (default 1, one per reverse proxy that appends to the header: 2 behind the Certificates-page edge
  proxy or any other proxy in front of the bundled nginx, and 2 in the shipped Kubernetes manifests,
  Ingress then `op-gateway-web`).
- **Redirect URIs** are https, loopback `http` (127.0.0.1, `[::1]`, `localhost`; the port is ignored
  when matching, the host literal, path and query are not), or a private-use scheme (`vscode`,
  `cursor`, or reverse-domain). Everything else matches exactly.
- **Authorization request.** An unknown client or redirect URI is answered with a static page and
  never redirected. Every other refusal is a static page too, with a "Return to the application"
  link carrying `error`, `state` and `iss` (RFC 9207) that the user clicks: anyone can register a
  client, so before the user has seen the consent page the gateway never navigates to a redirect URI
  on its own (no open redirector, RFC 9700 4.11.2). Only the consent decision (code or
  `access_denied`) redirects.
  A pending request lives 10 minutes in memory (bounded, 120 per client IP per hour), belongs to the
  first user who opens it, and only a portal session decides it: an API token or a service principal
  cannot consent. The decision is a state change with the `X-OP-CSRF` header ([§3](#3-portal-sessions-and-csrf)).
- **Codes and tokens.** A code is single use (consumed atomically) and valid 60 s; access tokens
  (`opmcp_at_…`, 1 h) and refresh tokens (`opmcp_rt_…`, 30 days sliding, rotated on every use) are
  256-bit random values. All of them are stored as SHA-256 hashes only and bound to the client, the
  redirect URI (codes) and the resource. A code presented twice and a spent refresh token presented
  again (or a refresh that loses the rotation race) revoke every token of the grant and delete it;
  the code is marked reused, so tokens its first exchange stores afterwards are revoked as well. A
  refresh stores its new tokens before it spends the old one. Revocation ignores a token presented
  with another client's `client_id` (RFC 7009).
- **No new rights.** A connected client inherits live from an API token chosen at consent (the
  parent token): the parent is read on every exchange, refresh and request, so disabling, expiring
  or deleting it locks the client at once. The access token is accepted **only on `/mcp*`**: only
  the `/mcp` handler resolves it, and it is never forwarded upstream or to a container (containers
  get the per-server JWT, which names the OAuth `client_id`). See [ADR-173](../09-architecture-decisions.md).
- **Admins** see how many connections a user has, never the connections' tokens.

## 17. Agent run tokens and the agent access setting

Agent workloads ([Agent Workloads](agent-workloads.md), [ADR-176](../09-architecture-decisions.md#adr-176--agents-use-the-gateway-under-per-session-run-tokens-bound-to-a-parent-token-and-the-workload-servers-address)) add one credential and a handful of settings and rights.

- **Run tokens** (`opagt_` + 43 base64url characters, one per agent session) resolve through one function
  (`resolveRunBearer`) to the **parent** API token, read live on every request. They are valid only on
  `/v1/`, `/mcp`, `/vault/v1/`, `/git/` and `/broker/`; the `/openai/` and `/anthropic/` twins, `/acp/`, the
  portal API and container URLs treat them as an unknown bearer (`401 auth.invalid_token`), and so does every
  refusal (revoked, expired, session ended, parent disabled or expired, `agent_access` no longer covering the
  template, module off, address mismatch). The path gate runs before any read. The stored form is the SHA-256
  hash plus a sealed copy (`enc:`); a disk store without the capture key refuses agent sessions.
- **Catalog fetch over http.** The reference image's catalog step sends the run token to the gateway URL to read `/v1/models`. An `https` URL is never downgraded and `http` on loopback is allowed; any other `http` would carry the token in the clear and needs the template's `catalog_allow_http` (default off, `OP_CATALOG_ALLOW_HTTP=1`; the `OP_` prefix is reserved, so a vault release cannot set it) ([Agent Workloads §3.1](agent-workloads.md#31-the-reference-image)).
- **Address binding** (template `bind_run_token_address`, default on) accepts a run token only from an address
  the workload server's ServerAgent connects from, resolved like the access log (trusted proxy hops). It is
  defense in depth: it assumes the backend is reachable only through the trusted proxy chain, because a private
  host that reaches the backend port directly can forge `X-Forwarded-For`. It fails closed after a gateway
  restart until the ServerAgent stream reconnects.
- **`agent_access`** (token setting `none`, `all`, `selected`; default `none`, existing tokens included) narrows
  what a bearer principal may use, **every** bearer principal and the portal's `?usable=1` lists included. A
  service token cannot carry agent settings (`400 agents.service_not_supported`); a selection the owner cannot
  use is `400 agents.template_not_usable`, an invalid value `400 token.agent_access_invalid`.
- **`/acp`** accepts a user API token only (no run token, OAuth access token or service token) with
  `gateway:use` and `agent_access` covering the template, and re-checks it every 60 s. A token reaches exactly the
  sessions it is the parent of; every other session id, an admin's view of another user's included, is `-32002`
  "session not found".
- **Rights.** `can_create_own_agents` sits on the existing manager-rights model (`user_group_managers`, migration
  158, default off). The six older manager flags default on in the portal's "promote to manager" form; the storage right,
  the workload right and this one default off, so an owner who wants to grant only `can_create_own_agents` must
  untick the first six flags. It has no implicit holder. `user_agents_allowed` is a per-server opt-in that needs
  only the workload module. Operator templates are managed with the workload right; shared vault entries need
  system scope. Admins see session metadata only (`?all=1`, no chat id, no stop reason), may force-stop any
  session, and can never read another user's chat or reach their session.
- **Portal session API under a bearer.** A plain API bearer on the portal session API
  (`/api/portal/agents/sessions`, the chat event streams) sees all of its user's sessions, the same as chats. It
  stops only the sessions it is the parent of: stopping any other session of its user needs a portal session or
  an admin-scope bearer (`403 portal.principal_forbidden`), the rule of the vault writes below.
- **Vault.** Values are sealed (`capture.SealSecret`), write-only and absent from every log, usage row, chat
  document and response except the explicit on-demand release. Every write (create, update, delete, template
  grants, resource-group links; personal and shared) needs a management principal, a portal session or an
  admin-scope bearer (`principalMayManageTokenSetting`, the rule that also gates widening a token's
  `agent_access`); a plain `gateway:use` bearer gets `403 portal.principal_forbidden` and may only read. Otherwise
  such a bearer, for example the editor token handed to `op-acp`, could turn release on for its owner's entry and
  read it back through a session it opens. A disk store without the capture key refuses
  entries (`409 vault.key_required`). The vault's grants (owner to template, shared entry to resource group) and
  the selection of entries per token and per session are described in
  [Agent Workloads §8](agent-workloads.md#8-the-credential-vault).
- **Risks.** A released credential can leave the container (unrestricted egress until #528); a leaked run
  token is bound to the session, its parent and, by default, the workload server's address.

### Still no OIDC login

The gateway's only authentication method for the portal remains local email and password
(optionally gated by TOTP, [§9](#9-totp-two-factor-authentication)). There is no OIDC/SSO
integration; a deployment that needs federated identity must front the gateway with its own
identity-aware proxy. The session and scope model (cookie-carried opaque session ID, resolved
server-side to an `auth.Token`) places no protocol-specific assumption in the request path, which
keeps the door open for an OIDC login method as an additional way to reach `IssueSession`.

## 18. File areas, projects and agent grants

How [File Areas](file-areas.md) are protected, beyond the encryption itself
([File Areas §3](file-areas.md#3-keys-and-what-storage-sees)).
Decision: [ADR-189](../09-architecture-decisions.md#adr-189--file-projects-are-separate-from-usage-projects).

- **Per-call caller checks.** The gateway's area client resolves an area for the caller of each call
  (`AreaAccessFor`), never once per process or per chat: a user area for its owner, a project area for a member of
  that project with a role that allows the operation, a group area for a member of the group. A role change or a
  removal applies to the next call, and open chats of the removed member end with the reason `member_removed` or
  `role_changed` ([Agent Workloads](agent-workloads.md#10-the-serveragent)).
- **File project roles.** `owner`, `writer`, `reader`. A project has one owner, who manages members, invites,
  storage placement and deletion; writers write and may start shared chats; readers read. The owner cannot demote
  themself (`file_projects.last_owner`); when the owner leaves, the longest-standing writer becomes owner, and with
  no writer the project is soft-deleted. There is no administrator bypass: an administrator who is not a member has
  no access to the project's files, chats or member list through the portal; the admin routes show metadata only
  (above).
- **Invites do not reveal accounts.** An invite names an e-mail address. The answer is the same whether or not the
  address has an account (202), the mail carries a single-use token valid 7 days, at most 20 invites an hour are sent
  per project (`file_projects.invite_rate_limited`), and accepting needs the signed-in account to match the invited
  address. A deployment without mail refuses with `file_projects.mail_unavailable`. The `candidates` route
  is for owners only and lists at most 20 names (no e-mail addresses) of users who share an active user group or a
  live project with the owner; an owner can add only such a user at once, and any other id is
  `file_projects.user_not_found`.
- **Who holds an area's secret.** An area has three kinds of secret holders: the gateway (principal `gateway`), an
  agent session (`agent_session:<id>`, its working copy) and a workload container (`workload:<id>`, its volume).
  Storage servers authorize an operation by the grant in the area's document and know nothing about users. A grant
  carries the `exclusive` flag for an area with a lease ([File Areas §15](file-areas.md#15-exclusive-areas-leases-fencing-epochs-and-snapshot-marks)).
- **The relay authenticates by the area bearer alone.** `/api/agent/v1/area-relay/{area}/...` accepts the area's own
  bearer, not the ServerAgent token, so a ServerAgent token does not open any area and an area bearer does not open
  any other route. An agent session's area bearers are revoked after the confirmed stop of the instance (or after 75 minutes
  without one), so a session's copy cannot outlive it ([Agent Workloads §10.1](agent-workloads.md#101-area-working-copies)).
- **Keys.** The data key of an area is sealed with the capture cipher and handed to a holder in the document the
  holder needs: the agent working copy in the instance's `X-OP-Instance-Areas` header, a workload volume in the
  workload document. A workload server therefore holds the plaintext of its working copies and volumes while they
  are mounted; this is an accepted exposure ([§11 risks](../11-risks-and-technical-debt.md#111-operational-risks)).
- **Mounts.** The ServerAgent mount policy allows one bind mount, a directory the ServerAgent created itself
  ([ADR-186](../09-architecture-decisions.md#adr-186--the-mount-policy-allows-one-bind-mount-a-directory-the-serveragent-created-itself)),
  so a template or container cannot name a host path.
- **Lease break is guarded.** Restore and break-lease are admin-only, apply to workload volume areas only, take the
  lease under the holder `gateway-restore/<job>`, and a break compares the holder to the one the admin saw.

---

Related: [Certificates & TLS](certificates-tls.md) ·
[Networking & Mesh (NetBird)](networking-mesh.md) ·
[Persistence](persistence.md) · [Configuration](configuration.md) ·
[Configuration & Environment Variables reference](../reference/config-env.md) ·
[HTTP API Surface reference](../reference/api-surface.md)
