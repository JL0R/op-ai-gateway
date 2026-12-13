# GitHub Copilot Subscription Vendor Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A personal, never-shared `github_copilot` subscription vendor account that serves every Copilot chat, decision and image model over the model's own wire, with real per-request cost, a credit snapshot and an owner-set overage switch.

**Architecture:** `vendorauth` gains the Copilot device flow, token exchange, discovery and quota pull. The resolver builds a Copilot target **per catalog row** from the row's stored `supported_endpoints`, reusing the three existing vendor clients (`vendor_anthropic`, `vendor_openai_subscription`, `vendor_openai`); the gateway's dispatch layer re-exchanges the bearer, substitutes the account's API host, adds the Copilot headers, strips `copilot_usage` / `[DONE]` and records the stated cost. Decisions and images are the last, cuttable phase.

**Tech Stack:** Go 1.26 (`gateway/backend`, module `op-ai-gateway`), SQLite + PostgreSQL via `internal/store`, React/TypeScript/Vite portal (`gateway/frontend`), vitest.

**Spec:** `docs/superpowers/specs/2026-12-13-github-copilot-vendor-design.md` — read it first; this plan argues from it and cites its sections as "spec §x".

## Global Constraints

- Vendor id `github_copilot`, portal label "GitHub Copilot"; `auth_type = subscription` only; api_key create → existing `400 vendor_account.auth_type_invalid`.
- Never shared: every raise above `none` refused (`409 vendor_account.not_shareable`), effective share level always `none`, independent of `vendor_subscription_sharing_enabled`.
- Every reverse-engineered value lives in `internal/vendorauth/constants.go` marked `REVERSE-ENGINEERED / VERIFY-LIVE`; resolver copies carry the existing "routing cannot import vendorauth" comment.
- Client id `Iv1.b507a08c87ecfe98`; device flow `https://github.com/login/device/code` + `https://github.com/login/oauth/access_token` (`grant_type=urn:ietf:params:oauth:grant-type:device_code`, `scope=read:user`); exchange `GET https://api.github.com/copilot_internal/v2/token` (`Authorization: token <github token>`); quota `GET https://api.github.com/copilot_internal/user`.
- API host only from the exchange's `endpoints.api`; accepted only if `https`, no userinfo/path/query/fragment, host `api.githubcopilot.com` or `api.<label>.githubcopilot.com`. Anything else: no request, no bearer.
- Static Copilot headers: `Editor-Version: vscode/<v>`, `Editor-Plugin-Version: copilot-chat/<v>`, `Copilot-Integration-Id: vscode-chat`, `User-Agent: GitHubCopilotChat/<v>`, `Openai-Intent: conversation-panel`; per request `X-Initiator` and `X-Request-Id` (fresh UUID).
- `X-Initiator`: `agent` iff the last user-role turn contains any tool result (Messages `tool_result`, Responses `function_call_output` / `custom_tool_call_output`, chat-completions `tool` message after the last user message); else `user`. Not configurable.
- Cost: `total_nano_aiu / 1e9 × 0.01` USD, stored per usage event; for Copilot rows it is the vendor cost everywhere §5.6 of the vendor chapter reads one.
- "Allow overage" per account, owner-only, **default off**.
- Credentials (GitHub token, Copilot bearer) never reach a client, log line, payload capture or portal DTO.
- No new feature flag: gated by `vendor_accounts_enabled` + `vendor_subscriptions_enabled`.
- Next migration number: **136** (latest is 135); ADR number: highest at finalize + 1 (currently 144 → 145).
- Commits and PRs name no AI assistant (no co-author trailer). Repo-facing text in English.
- Store changes are verified with `OP_AI_GATEWAY_TEST_POSTGRES_DSN='postgres://postgres:postgres@127.0.0.1:5432/op_test?sslmode=disable'` set, not only SQLite.

## Review Focus

1. **Bearer expiry during use** — a Copilot bearer past `expires_at` (or within the 2-minute buffer) is re-exchanged before dispatch; exchange `401/403` → `needs_reconnect`; network/`5xx` → request proceeds without bearer, account untouched. (Task 6 tests)
2. **A hostile or unexpected `endpoints.api`** — `http://`, a foreign host, `api.githubcopilot.com.evil.test`, a path — must never receive the bearer; the request fails closed. (Task 3 and Task 6 tests)
3. **SSE framing** — a `copilot_usage` event split across two reads, or `message_stop` + `copilot_usage` + `[DONE]` in one read, must be filtered per event, with the cost still captured. (Task 9 tests)
4. **Stale credit snapshot** — credits read 0 but `quota_reset_date` has passed: the account must serve again without waiting for a pull. (Task 11 test)
5. **A row whose endpoints the gateway cannot serve** (embeddings, legacy models, `ws:/responses` only) — never listed, never routed, no panic on an empty endpoint list. (Task 4 and Task 7 tests)

---

## Phase 1 — Data model and vendor identity

### Task 1: Vendor id, subscription-only create, never shareable

**Files:**
- Modify: `gateway/backend/internal/routing/store.go:316-346` (constant)
- Modify: `gateway/backend/internal/portal/service_vendor_accounts.go` (`normalizeVendorAccountVendor` :457, `CreateVendorAccount` :1285 preset block ≈1307, `effectiveVendorAccountShareLevel` :805)
- Modify: `gateway/backend/internal/portal/service_vendor_sharing.go` (`checkVendorAccountSubscriptionRaise` :359)
- Modify: `gateway/backend/internal/portal/service.go` (error var), `gateway/backend/internal/gateway/portal_vendor_account_endpoints.go` (`portalVendorAccountErrRows` ≈910)
- Test: `gateway/backend/internal/portal/service_vendor_copilot_test.go` (new)

**Interfaces:**
- Produces: `routing.VendorGitHubCopilot = "github_copilot"`; `func routing.IsCopilotVendor(v string) bool`; `portal.ErrVendorAccountNotShareable` → HTTP `409 vendor_account.not_shareable`.

- [ ] **Step 1: Write failing tests** in `service_vendor_copilot_test.go`:
  - `TestCreateCopilotAccountSubscriptionOnly`: create `{vendor: "github_copilot", auth_type: "api_key"}` → `errors.Is(err, ErrVendorAccountAuthTypeInvalid)`; with `auth_type: "subscription"` → ok, DTO `Vendor == "github_copilot"`, `SubscriptionConnected == false`, zero model rows.
  - `TestCopilotAccountRaiseRefused`: owner is admin, sharing and subscription-sharing flags **on**, raise to `shared` → `errors.Is(err, ErrVendorAccountNotShareable)`; stored `ShareLevel` still `none`.
  - `TestCopilotEffectiveShareLevelAlwaysNone`: store a Copilot account with `ShareLevel = shared` written directly through the store → `effectiveVendorAccountShareLevel` returns `none`, and `VendorAccountsForRouting` for a second principal provisioned into a linked resource group returns no Copilot account.
  - `TestCopilotLowerStillAllowed`: lowering that directly-written account to `none` succeeds (cleanup path stays open).
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/portal/ -run 'Copilot' -v` → FAIL (undefined `routing.VendorGitHubCopilot`).
- [ ] **Step 3: Implement.** Add the constant and `IsCopilotVendor`; accept it in `normalizeVendorAccountVendor`; in `CreateVendorAccount` mirror the preset block (Copilot + non-subscription → `ErrVendorAccountAuthTypeInvalid`); in `checkVendorAccountSubscriptionRaise` return `ErrVendorAccountNotShareable` first for Copilot; in `effectiveVendorAccountShareLevel` return `routing.VendorShareLevelNone` for Copilot; add the error row (409).
- [ ] **Step 4: Run** the same command → PASS; then `go test ./internal/portal/ ./internal/gateway/ -run 'VendorAccount'` → PASS.
- [ ] **Step 5: Commit** `feat(vendor): github_copilot vendor id, subscription-only, never shared`.

### Task 2: Migration 136 and store fields

**Files:**
- Modify: `gateway/backend/internal/store/migrate.go` (append `{version: 136, name: "github_copilot_vendor", up: migration136Up}` after :170; function at file end)
- Modify: `gateway/backend/internal/routing/store.go` (`VendorAccount` :352, `VendorAccountModel` :459, `VendorAccountUsage` :487, `MergeVendorAccountUsage` :515, store interface ≈3801-3872)
- Modify: `gateway/backend/internal/store/sqlite_vendor_accounts.go` (`vendorAccountColumns` :32, `scanVendorAccount` :491, `VendorAccountModels` :342, `SetVendorAccountModels` :371, usage upsert/scan :416-467, new narrow writer)
- Modify: `gateway/backend/internal/routing/memory_store.go` (:3536 create zeroes flag, :3554, narrow writers ≈3710-3765, models :3867-3883, usage :3907)
- Modify: `gateway/backend/internal/usage/recorder.go` (`Event` :21), `gateway/backend/internal/store/sqlite_usage.go` (`Record` :61-121, select lists :224/:250, `usageEventColumns` :454, scans ≈405/≈790)
- Regenerate: `gateway/backend/internal/tracing/routingstore_gen.go` (`go generate ./internal/tracing/`)
- Test: `gateway/backend/internal/store/migration136_github_copilot_vendor_test.go` (new); extend `vendor_account_column_parity_test.go`, `vendor_account_models_test.go`, `schema_column_coverage_test.go`, `vendor_account_narrow_writers_test.go`, `conformance_test.go`

**Interfaces:**
- Produces:
  - `VendorAccount.AllowOverage bool` (column `vendor_accounts.allow_overage integer not null default 0`; create always writes false).
  - `VendorAccountModel.Endpoints []string` (column `vendor_account_models.supported_endpoints text not null default ''`, JSON array; `''` and `[]` both read as nil).
  - `VendorAccountUsage.Overage string` (`""` unknown | `"permitted"` | `"not_permitted"`) and `VendorAccountUsage.OverageUsed string` (decimal text, `""` unknown) (columns `vendor_account_usage.overage text not null default ''`, `overage_used text not null default ''`); `MergeVendorAccountUsage` keeps the old value when the new one is `""`.
  - `usage.Event.VendorCostUSD *float64` (column `usage_events.vendor_cost_usd double precision` nullable).
  - Store method `UpdateVendorAccountAllowOverage(ctx context.Context, id string, enabled bool) error` (narrow single-column writer, `requireAffected`).
  - Constants `routing.VendorOverageUnknown = ""`, `VendorOveragePermitted = "permitted"`, `VendorOverageNotPermitted = "not_permitted"`.

- [ ] **Step 1: Write failing tests:**
  - `TestMigration136AddsCopilotColumns` (`forEachDialectMigratedTo(t, 135, …)` then migrate to 136): the five columns exist with their defaults; an existing account reads `AllowOverage == false`, an existing model row reads `Endpoints == nil`, an existing usage event reads `VendorCostUSD == nil`.
  - `TestConformanceAllowOverageRoundTrip` (patterned on `TestConformanceDecisionEmulationRoundTrip` :9521): create → false; `UpdateVendorAccountAllowOverage(true)` → reads true; a full-row `UpdateVendorAccount` does not reset it; unknown id → not-found error.
  - `TestRoutingStoreVendorAccountModelsEndpointsRoundTrip`: set rows with `Endpoints: []string{"/v1/messages","/chat/completions"}` and one with nil → read back equal (order preserved) on memory, SQLite, Postgres.
  - `TestConformanceUsageEventVendorCostUSD`: record one event with `VendorCostUSD = ptr(0.000105)` and one with nil → `Query` / `VendorAccountEvents` return the same values.
  - `TestMergeVendorAccountUsageKeepsOverage`: merge a snapshot with `Overage: ""` over one with `"permitted"` → `"permitted"`.
  - Add the new columns to the `seeded`/covered lists of `TestVendorAccountsSchemaColumnsAllCovered`, `TestVendorAccountModelsSchemaColumnsAllCovered`, `TestUsageEventsSchemaColumnsAllCovered`, and the reader-parity test.
- [ ] **Step 2: Run** `go test ./internal/store/ ./internal/routing/ -run 'Migration136|AllowOverage|EndpointsRoundTrip|VendorCostUSD|KeepsOverage|SchemaColumns|ReadersAgree'` → FAIL.
- [ ] **Step 3: Implement** `migration136Up` with `addColumnIfMissing` for each column (pattern `migration122Up` :5420), the struct fields, the SQL column lists/scans/inserts, the memory store, the narrow writer, the merge rule. Regenerate tracing wrappers.
- [ ] **Step 4: Run** `OP_AI_GATEWAY_TEST_POSTGRES_DSN=… go test ./internal/store/ ./internal/routing/ ./internal/usage/` → PASS (Postgres leg must not skip: check `-v` output shows the postgres subtests ran). Then `go test ./internal/archtest/` → PASS.
- [ ] **Step 5: Commit** `feat(store): migration 136 — copilot endpoints, allow_overage, overage snapshot, stored vendor cost`.

---

## Phase 2 — `vendorauth`

### Task 3: Copilot constants, token set, device flow, exchange, host allowlist, refresh

**Files:**
- Modify: `gateway/backend/internal/vendorauth/constants.go` (new const block + `CopilotEndpoints`)
- Modify: `gateway/backend/internal/vendorauth/tokens.go` (`TokenSet` :18, redaction :95-106)
- Create: `gateway/backend/internal/vendorauth/copilot.go`
- Test: `gateway/backend/internal/vendorauth/copilot_test.go`

**Interfaces:**
- Produces:
  - Constants: `CopilotClientID`, `CopilotDeviceCodeURL`, `CopilotAccessTokenURL`, `CopilotTokenExchangeURL`, `CopilotUserURL`, `CopilotScope = "read:user"`, `CopilotIntegrationID = "vscode-chat"`, `CopilotOpenAIIntent = "conversation-panel"`, `CopilotEditorVersionDefault`, `CopilotPluginVersionDefault` (look up the current VS Code stable and Copilot Chat release at implementation time; record the date in the comment; the spike's `1.99.3` / `0.26.7` drew a "please update" warning).
  - `type CopilotEndpoints struct { ClientID, DeviceCodeURL, AccessTokenURL, TokenExchangeURL, UserURL string }`; `func DefaultCopilotEndpoints() CopilotEndpoints`.
  - `type CopilotHeaders struct { EditorVersion, PluginVersion string }`; `func (h CopilotHeaders) Static() map[string]string` (the five static headers of Global Constraints; empty fields fall back to the defaults).
  - `TokenSet` new fields: `GitHubToken string \`json:"github_token,omitempty"\``, `APIHost string \`json:"api_host,omitempty"\``. For a Copilot set `AccessToken` is the Copilot bearer, `ExpiresAt` its expiry, `PlanType` the `sku`. `GitHubToken` is redacted in `String/GoString/LogValue`.
  - `type CopilotDevice struct { DeviceCode, UserCode, VerificationURI string; Interval, ExpiresIn time.Duration }`
  - `func CopilotDeviceStart(ctx context.Context, c *http.Client, ep CopilotEndpoints) (CopilotDevice, error)`
  - `type CopilotPollState int` with `CopilotPollPending`, `CopilotPollSlowDown`, `CopilotPollDone`
  - `func CopilotDevicePoll(ctx context.Context, c *http.Client, ep CopilotEndpoints, deviceCode string) (githubToken string, state CopilotPollState, err error)` — `expired_token` / `access_denied` return an error that `errors.Is(err, ErrAuthRejected)`.
  - `func ValidCopilotAPIHost(raw string) (string, bool)` — returns the normalized `https://host` root.
  - `func ExchangeCopilotToken(ctx context.Context, c *http.Client, ep CopilotEndpoints, h CopilotHeaders, githubToken string) (TokenSet, error)` — `401/403` → `ErrAuthRejected`; `404` → `ErrCopilotNoSeat` (new sentinel, VERIFY-LIVE); invalid `endpoints.api` → `ErrBadTokenResponse`; a missing `endpoints.api` → default `https://api.githubcopilot.com`.
  - `func EnsureFreshCopilot(ctx context.Context, c *http.Client, ep CopilotEndpoints, h CopilotHeaders, ts TokenSet, buffer time.Duration) (TokenSet, bool, error)` — re-exchanges when `ts.AccessToken == ""`, `ts.ExpiresAt` zero, or `NeedsRefresh(now, buffer)`; keeps `GitHubToken`.

- [ ] **Step 1: Write failing tests** (`httptest` servers via a `CopilotEndpoints` pointing at them; `rewriteTransport` from `validate_test.go:57` for fixed URLs):
  - `TestCopilotDeviceStartParsesRFC8628`: server returns `{device_code, user_code:"2531-20E6", verification_uri, interval:5, expires_in:899}` → fields set, request body form-encoded with `client_id` and `scope=read:user`.
  - `TestCopilotDevicePollStates`: `authorization_pending` → Pending; `slow_down` → SlowDown; `{access_token:"gho_x", token_type:"bearer"}` → Done + token; `expired_token` and `access_denied` → `ErrAuthRejected`.
  - `TestExchangeCopilotTokenBusinessHost`: answer `{token:"tid=…", expires_at: now+86400, refresh_in: 86340, sku:"copilot_for_business_seat_quota", endpoints:{api:"https://api.business.githubcopilot.com"}}` → `APIHost == "https://api.business.githubcopilot.com"`, `PlanType` = sku, `ExpiresAt` set, `GitHubToken` kept, request carries `Authorization: token gho_x` and `Editor-Version`.
  - `TestValidCopilotAPIHost` table: accept `https://api.githubcopilot.com`, `https://api.business.githubcopilot.com/`; reject `http://api.githubcopilot.com`, `https://evil.test`, `https://api.githubcopilot.com.evil.test`, `https://u:p@api.githubcopilot.com`, `https://api.githubcopilot.com/v1`, `https://api.githubcopilot.com?x=1`, `https://proxy.business.githubcopilot.com`, `""`.
  - `TestExchangeCopilotTokenRejectsForeignHost`: `endpoints.api = "https://evil.test"` → `ErrBadTokenResponse`, no token returned.
  - `TestExchangeCopilotTokenStatuses`: 401 and 403 → `ErrAuthRejected`; 404 → `ErrCopilotNoSeat`; 500 → neither.
  - `TestEnsureFreshCopilot`: fresh set → unchanged, `changed == false`, no request; set expiring in 1 min with 2-min buffer → one exchange, `changed == true`.
  - `TestTokenSetRedactsGitHubToken`: `fmt.Sprintf("%v", ts)` and the `slog` value do not contain the token.
- [ ] **Step 2: Run** `go test ./internal/vendorauth/ -run 'Copilot|RedactsGitHub' -v` → FAIL.
- [ ] **Step 3: Implement** in `copilot.go` using the existing `wire.go` helpers (`post`, `sendCapped`, `newStatusError`); `withoutRedirects` for the exchange.
- [ ] **Step 4: Run** the same → PASS; `go test ./internal/archtest/` → PASS (vendorauth still imports only stdlib + `capture`).
- [ ] **Step 5: Commit** `feat(vendorauth): copilot device flow, token exchange and host allowlist`.

### Task 4: Copilot validation, discovery and quota pull

**Files:**
- Modify: `gateway/backend/internal/vendorauth/validate.go` (`CredentialStatus` :36), `discover.go` (`DiscoveredModel` :41), `usage.go` (`OpenAISubscriptionUsage` :44)
- Modify: `gateway/backend/internal/vendorauth/copilot.go`
- Test: `gateway/backend/internal/vendorauth/copilot_test.go`

**Interfaces:**
- Consumes: Task 3 `CopilotEndpoints`, `CopilotHeaders`, `ExchangeCopilotToken`.
- Produces:
  - `StatusNoEntitlement CredentialStatus` (new, appended after `StatusUnverifiable`).
  - `func ValidateCopilotGitHubToken(ctx context.Context, c *http.Client, ep CopilotEndpoints, h CopilotHeaders, githubToken string) CredentialCheck` — the exchange as probe: ok → `StatusValid` (with `PlanType`); `ErrAuthRejected` → `StatusInvalid`; `ErrCopilotNoSeat` → `StatusNoEntitlement`; else `StatusUnverifiable`.
  - `DiscoveredModel.Endpoints []string` (nil for every other vendor).
  - `func DiscoverCopilotModels(ctx context.Context, c *http.Client, apiHost, bearer string, h CopilotHeaders) ([]DiscoveredModel, DiscoveryStatus)` — keeps a model iff `capabilities.type ∈ {chat, decisions, image}`, at least one endpoint in `CopilotServableEndpoints`, and `policy.state` absent or `"enabled"`; `Endpoints` = the servable subset in Copilot's order; `DisplayName` = `name`.
  - `var CopilotServableEndpoints = []string{"/v1/messages","/responses","/chat/completions","/v1/decisions","/v1/systemone","/v1/images/generations","/v1/images/edits"}`.
  - `OpenAISubscriptionUsage` new fields `Overage string` and `OverageUsed string` (same enum as Task 2; `""` unknown).
  - `func FetchCopilotUsage(ctx context.Context, c *http.Client, ep CopilotEndpoints, h CopilotHeaders, githubToken string) (OpenAISubscriptionUsage, DiscoveryStatus)` — from `quota_snapshots.premium_interactions`: `SpendUnit = "credits"`, `SpendLimit = entitlement`, `SpendRemaining = remaining`, `SpendUsed = entitlement − remaining`, `SpendUsedPct = 100 − percent_remaining`, `SpendResetAt` = `quota_reset_date_utc` (else `quota_reset_date` at 00:00 UTC), `Overage` from `overage_permitted`, `OverageUsed = overage_count`, `CreditStatus = "unlimited"` when `unlimited` else `"has_credits"` / `"none"` by `remaining > 0`; window fields -1.

- [ ] **Step 1: Write failing tests:**
  - `TestValidateCopilotGitHubToken`: exchange 200 → Valid; 401 → Invalid; 404 → NoEntitlement; 502 → Unverifiable.
  - `TestDiscoverCopilotModelsFilters` with a fixture built from the spike's `/models` shape (spec §4 table): keeps `claude-sonnet-5.5` (`[/v1/messages,/chat/completions]`), `gpt-5.3-codex` (`[/responses]` — `ws:/responses` dropped), `gemini-4-hydrogen` (`[/chat/completions]`), `gpt-6-luna-decisions` (`[/v1/decisions]`), `microsoft-decision-1-1` (`[/v1/systemone]`), `gpt-image-2.5-flare` (both image endpoints), `claude-opus-5` (picker false, still kept); drops `text-embedding-3-small` (embeddings), `gpt-4.1` (no endpoints), a fixture row with `policy.state: "disabled"`, and a chat row whose only endpoint is `ws:/responses`.
  - `TestDiscoverCopilotModelsEmptyIsUnverifiable`: `{data: []}` → `DiscoveryUnverifiable`.
  - `TestFetchCopilotUsageBusiness`: spike fixture (`entitlement 1900, remaining 1900, percent_remaining 100, overage_permitted true, overage_count 0, unlimited false`, reset `2027-01-01`) → `SpendLimit "1900"`, `SpendRemaining "1900"`, `SpendUsedPct 0`, `SpendResetAt 2027-01-01T00:00:00Z`, `Overage "permitted"`, `CreditStatus "has_credits"`, `FiveHourPct -1`.
  - `TestFetchCopilotUsageExhausted`: `remaining 0, percent_remaining 0, overage_permitted false` → `SpendUsedPct 100`, `Overage "not_permitted"`, `CreditStatus "none"`.
- [ ] **Step 2: Run** `go test ./internal/vendorauth/ -run 'Copilot' -v` → FAIL.
- [ ] **Step 3: Implement** with `fetchModelList` (:200, 8 MiB cap) for discovery and `maxUsageResponseBytes` for the quota.
- [ ] **Step 4: Run** → PASS; whole package `go test ./internal/vendorauth/` → PASS (existing usage parsers unaffected by the two new fields).
- [ ] **Step 5: Commit** `feat(vendorauth): copilot validation, model discovery and quota pull`.

---

## Phase 3 — Portal connect, discovery and usage

### Task 5: Connect (device flow + import) for Copilot

**Files:**
- Modify: `gateway/backend/internal/portal/service_vendor_device_connect.go` (pending entry :41, `deviceConnectableVendorAccount` :121, `BeginVendorAccountDeviceConnect` :170, `PollVendorAccountDeviceConnect` :210)
- Modify: `gateway/backend/internal/portal/service_vendor_connect.go` (`vendorConnectState` :59, `ConnectVendorAccountImport` :243, `importedTokenSet` :283, `BeginVendorAccountConnect` :310)
- Modify: `gateway/backend/internal/portal/service_vendor_validation.go` (`VendorCredentialValidators` :89, `validateSubscriptionToken` :149, `checkSubscriptionTokenSet` :171)
- Modify: `gateway/backend/internal/portal/service.go` (`ServiceDeps` ≈789: `VendorCopilotEndpoints vendorauth.CopilotEndpoints`; errors), `gateway/backend/internal/portal/service_vendor_settings.go` (editor-version setting), `gateway/backend/internal/portal/service_system_settings.go` (DTO/update/validation like `VendorOpenAICodexClientVersion` :989/:1176/:1942)
- Modify: `gateway/backend/internal/gateway/portal_vendor_account_endpoints.go` (error rows; device-unsupported message :984), `gateway/backend/internal/gateway/system_settings_endpoints.go` (:151 pattern)
- Test: `gateway/backend/internal/portal/service_vendor_copilot_connect_test.go` (new)

**Interfaces:**
- Consumes: Task 3/4 vendorauth functions; Task 1 `IsCopilotVendor`.
- Produces:
  - System setting `vendor_copilot_editor_version` (format `<vscode>/<copilot-chat>`, e.g. `1.107.0/0.33.0`; empty = defaults; max 64; invalid → `400 system.vendor_copilot_editor_version_invalid`); `func (s *Service) VendorCopilotHeaders(ctx context.Context) vendorauth.CopilotHeaders`.
  - `ErrVendorAccountConnectNoCopilotSeat` → `400 vendor_account.connect_no_copilot_seat`.
  - Device begin/poll accept OpenAI **and** Copilot accounts (Anthropic still `ErrVendorAccountDeviceUnsupported`); the pending entry gains `vendor, deviceCode string; interval time.Duration; nextPollAt time.Time` so a poll before `nextPollAt` answers `{connected:false}` without an upstream call, and `slow_down` adds 5 s.
  - Copilot import: `ConnectVendorAccountImportRequest.AccessToken` is the **GitHub token**; it is exchanged immediately; the stored set is the exchange result.
  - `BeginVendorAccountConnect` (code paste) for Copilot → `ErrVendorAccountDeviceUnsupported`-style refusal, new `ErrVendorAccountCodeFlowUnsupported` → `400 vendor_account.code_flow_unsupported`.

- [ ] **Step 1: Write failing tests** (fake `VendorCopilotEndpoints` on `httptest`):
  - `TestCopilotDeviceConnectHappyPath`: begin → `{user_code, verification_url}`; poll pending → `false`; poll done → `true`, account `active`, sealed set opens to `GitHubToken == "gho_x"`, `APIHost` business host, discovery ran (model rows written with `Endpoints`).
  - `TestCopilotDeviceConnectHonoursInterval`: two polls within the interval → upstream hit once.
  - `TestCopilotDeviceConnectSlowDown`: `slow_down` → next allowed poll ≥ interval + 5 s.
  - `TestCopilotImportExchangesGitHubToken`: import `{access_token:"gho_x"}` → stored set has bearer and host; DTO never contains `gho_x` or the bearer (marshal the DTO and `strings.Contains` both → false).
  - `TestCopilotImportNoSeat`: exchange 404 → `ErrVendorAccountConnectNoCopilotSeat`, nothing stored.
  - `TestCopilotImportRejected`: exchange 401 → `ErrVendorAccountConnectInvalidCredentials`, nothing stored.
  - `TestCopilotCodeFlowUnsupported`: `BeginVendorAccountConnect` → `ErrVendorAccountCodeFlowUnsupported`.
  - `TestCopilotConnectBlockedWhenSubscriptionsOff`: switch off → `409 vendor_accounts.subscriptions_disabled` path (existing error).
  - `TestVendorCopilotEditorVersionSetting`: valid value round-trips; `"vscode/1"` or 65 bytes → invalid error.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'Copilot' -v` → FAIL.
- [ ] **Step 3: Implement** the vendor branches; wire `vendorauth.ExchangeCopilotToken` through a `VendorCredentialValidators.CopilotSubscription`-style injectable so tests stay hermetic; map `StatusNoEntitlement` to the new error.
- [ ] **Step 4: Run** → PASS; `go test ./internal/portal/ ./internal/gateway/` → PASS.
- [ ] **Step 5: Commit** `feat(portal): connect github copilot accounts by device flow or token import`.

### Task 6: Discovery, usage pull and refresh-by-exchange

**Files:**
- Modify: `gateway/backend/internal/portal/service_vendor_discovery.go` (`VendorModelDiscoverers` :171, `currentSubscriptionTokens` :541, `discoverSubscriptionModels` :566, `fetchVendorUsage` :627, `vendorModelRows` :895)
- Modify: `gateway/backend/internal/portal/vendor_catalog.go` (`vendorAPIFlavor` :94)
- Modify: `gateway/backend/internal/portal/service_vendor_usage_refresh.go` (`hasActiveVendorUsagePull` :136)
- Modify: `gateway/backend/internal/portal/service_vendor_discovery.go` `buildVendorUsageSnapshot` :688 (copy `Overage`, `OverageUsed`)
- Modify: `gateway/backend/internal/gateway/server.go` (`refreshSubscriptionTokenSet` :2683/2702, `resolveSubscriptionBearer` :2617, Copilot endpoints/headers fields beside `vendorOpenAIEndpoints` :964)
- Test: `gateway/backend/internal/portal/service_vendor_copilot_discovery_test.go`, `gateway/backend/internal/gateway/vendor_copilot_refresh_test.go` (new)

**Interfaces:**
- Consumes: Task 2 `VendorAccountModel.Endpoints`, usage fields; Task 3 `EnsureFreshCopilot`; Task 4 `DiscoverCopilotModels`, `FetchCopilotUsage`.
- Produces:
  - `func (s *Server) resolveSubscriptionBearer(ctx context.Context, accountID string) (bearer, accountIDHeader, apiHost string, ok bool)` — signature gains `apiHost` (empty for non-Copilot); callers updated.
  - Copilot `vendorModelRows`: `APIFlavor` derived from endpoints (`anthropic` if `/v1/messages`, else `openai_responses` if `/responses`, else `openai`, `decisions` / `openai_images` for those rows) — stored metadata only; `Endpoints` copied.
  - `currentSubscriptionTokens` for Copilot asks the refresher whenever `NeedsRefresh` (no `RefreshToken` condition).

- [ ] **Step 1: Write failing tests:**
  - `TestCopilotDiscoveryWritesEndpoints`: refresh models → rows equal the Task 4 fixture's kept set, each with `Endpoints`; a model prefix `cp/` yields `GatewayModel "cp/claude-sonnet-5.5"`, `UpstreamModel "claude-sonnet-5.5"`.
  - `TestCopilotDiscoveryEmptyKeepsOldRows`: discovery `Unverifiable` → previous rows kept.
  - `TestCopilotUsagePullWritesSnapshot`: `POST …/usage/refresh?force=1` → snapshot `SpendLimit "1900"`, `Overage "permitted"`, status `ok`; `hasActiveVendorUsagePull` true for Copilot; the OpenAI fetcher is **not** called (fake that fails the test if invoked).
  - `TestCopilotRefreshReexchanges` (gateway): sealed set with `ExpiresAt = now+1m` → `resolveSubscriptionBearer` returns the new bearer and host, persisted via `SetVendorAccountOAuthTokens`; two concurrent calls → one exchange (per-account lock).
  - `TestCopilotRefreshRejectedNeedsReconnect`: exchange 401 → `ok == false`, status `needs_reconnect`.
  - `TestCopilotRefreshTransientFailOpen`: exchange 503 → `ok == false`, status stays `active`.
  - `TestCopilotRefreshForeignHostFailsClosed`: exchange answers `endpoints.api = "https://evil.test"` → `ok == false`, no bearer returned, status stays `active`.
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/gateway/ -run 'Copilot' -v` → FAIL.
- [ ] **Step 3: Implement** the Copilot branches; `fetchVendorUsage` switches on vendor explicitly (Anthropic / OpenAI / Copilot), never "else OpenAI" for Copilot.
- [ ] **Step 4: Run** → PASS; full `go test ./internal/portal/ ./internal/gateway/` → PASS.
- [ ] **Step 5: Commit** `feat(vendor): copilot discovery, quota pull and refresh by token exchange`.

---

## Phase 4 — Serving chat models

### Task 7: Per-row Copilot target and listing parity

**Files:**
- Create: `gateway/backend/internal/routing/vendor_copilot.go`
- Modify: `gateway/backend/internal/routing/resolver.go` (`Target` :182 add `Vendor`, `OpenAIPathPrefixOrDefault` :364, `vendorAccountUsable` :1293, `vendorAccountModelTarget` :1413 subscription switch)
- Modify: `gateway/backend/internal/portal/service_vendor_listing.go` (`vendorModelServedFlavors` :334, `vendorAccountServedFlavors` :345)
- Modify: `gateway/backend/internal/provider/openai_compatible.go` (:64, :285, :792 path prefix), `gateway/backend/internal/gateway/native_passthrough.go` (`chatProviderPath` :322/:340)
- Test: `gateway/backend/internal/routing/vendor_copilot_test.go`, `gateway/backend/internal/portal/service_vendor_copilot_listing_test.go`

**Interfaces:**
- Consumes: Task 2 `VendorAccountModel.Endpoints`; Task 1 `IsCopilotVendor`.
- Produces:
  - Constants `CopilotEndpointMessages = "/v1/messages"`, `CopilotEndpointResponses = "/responses"`, `CopilotEndpointChat = "/chat/completions"`, `CopilotEndpointDecisions = "/v1/decisions"`, `CopilotEndpointSystemOne = "/v1/systemone"`, `CopilotEndpointImagesGenerations = "/v1/images/generations"`, `CopilotEndpointImagesEdits = "/v1/images/edits"` (copies of `vendorauth.CopilotServableEndpoints` with the routing-cannot-import comment).
  - `Target.Vendor string` — set on **every** vendor target (all builders), empty otherwise.
  - `const OpenAIPathPrefixNone = "-"`; `OpenAIPathPrefixOrDefault` returns `""` for it.
  - `func CopilotRowServedFlavors(m VendorAccountModel) []string` — the ONE rule resolver and listing share: `[openai, anthropic]` if the row has any of messages/responses/chat; `+ decisions` if decisions or systemone (Task 13 fills this in; until then the chat part only); `+ openai_images` if an images endpoint (Task 14).
  - `func copilotChatTarget(acc VendorAccount, m VendorAccountModel, model, apiFlavor, fineFlavor string) (Target, bool)` — common fields: `Subscription: true`, `Vendor: VendorGitHubCopilot`, `VendorAccountID`, owner, `Endpoint: ""` (host substituted at dispatch, Task 8), `ExtraHeaders` = the five static Copilot headers (resolver literal copy of `CopilotHeaders.Static()` defaults; Task 8 overrides versions from the setting), `APIFlavors: [openai, anthropic]`, no masquerade. Route table (spec §6.6):
    - row has `/v1/messages` → `Provider: ProviderVendorAnthropic`; `MessagesMode = passthrough` iff `fineFlavor == "anthropic_messages"`; else translate.
    - else row has `/responses` → `Provider: ProviderVendorOpenAISubscription`; `ResponsesMode = passthrough` iff `fineFlavor == openai_responses`; else translate.
    - else row has `/chat/completions` → `Provider: ProviderVendorOpenAI`, `OpenAIPathPrefix: OpenAIPathPrefixNone`, translate.
    - else → `false`.

- [ ] **Step 1: Write failing tests:**
  - `TestCopilotChatTargetTable` (table over the spec §6.6 chat rows): `claude-sonnet-5.5` + `anthropic_messages` → anthropic provider, MessagesMode passthrough; + `openai_chat` → anthropic provider, translate; `gpt-5.3-codex` + `openai_responses` → responses provider, passthrough; + `anthropic_messages` → responses provider, translate, `APIFlavors` contains `anthropic`; `gemini-4-hydrogen` + `anthropic_messages` → `vendor_openai`, prefix none; every target `Subscription == true`, `Vendor == "github_copilot"`, `APIToken == ""`, `Masquerade == ""`, headers contain `Copilot-Integration-Id`.
  - `TestCopilotRowWithoutServableEndpointNotRouted`: row `Endpoints: nil` and `["ws:/responses"]` → `ok == false`, no panic.
  - `TestOpenAIPathPrefixNone`: `Target{OpenAIPathPrefix: "-"}.OpenAIPathPrefixOrDefault() == ""`; `""` still `/v1`.
  - `TestResolveCopilotAnthropicDialectToGPT`: full `Resolve` with a Copilot account owning `gpt-5.3-codex` and an `anthropic_messages` request → a Copilot target (the OpenAI-subscription flavor guard at :1332 must not apply).
  - `TestCopilotListingParity` (portal): for each fixture row, `vendorModelServedFlavors` equals `CopilotRowServedFlavors`, and `/v1/models` for `anthropic` lists `gpt-5.3-codex` (served via translate) while a row with no servable endpoint is absent.
  - `TestOpenAICompatibleClientNoPrefix` (provider): target with prefix none → request path `/chat/completions`.
- [ ] **Step 2: Run** `go test ./internal/routing/ ./internal/portal/ ./internal/provider/ -run 'Copilot|PathPrefixNone|NoPrefix' -v` → FAIL.
- [ ] **Step 3: Implement**; `vendorAccountServedFlavors` keeps its per-account answer for other vendors and defers to `CopilotRowServedFlavors` per row for Copilot.
- [ ] **Step 4: Run** → PASS; `go test ./internal/routing/ ./internal/portal/ ./internal/provider/ ./internal/gateway/` → PASS.
- [ ] **Step 5: Commit** `feat(routing): per-model copilot targets over each model's native wire`.

### Task 8: Dispatch — host substitution, headers, X-Initiator

**Files:**
- Modify: `gateway/backend/internal/provider/upstream_auth.go` (`UpstreamAuth` :18 add `Endpoint string`; `WithUpstreamAuthHeaders` :35 → new `WithUpstreamAuthEndpoint`)
- Modify: `gateway/backend/internal/provider/multiplexer.go` (each `dispatch*` :55/:81/:178/:210/:225 copies the target and sets `Endpoint` from the ctx override when present)
- Modify: `gateway/backend/internal/gateway/server.go` (`subscriptionAuthCtx` :2571: gate `chatgpt-account-id` on `target.Vendor == VendorOpenAI`; Copilot: host override, header versions from the setting, `X-Request-Id`, `X-Initiator` from ctx)
- Create: `gateway/backend/internal/gateway/copilot_initiator.go`
- Modify: handler entry points that build the passthrough relay and the translate request (`native_passthrough.go` `proxyNative` :640 before :923; `inference_complete.go` `completeCaptureContext` :140; `stream_session.go` begin ≈161) to put the initiator on ctx for Copilot targets
- Test: `gateway/backend/internal/gateway/copilot_initiator_test.go`, `gateway/backend/internal/gateway/vendor_copilot_dispatch_test.go`, `gateway/backend/internal/provider/multiplexer_test.go`

**Interfaces:**
- Consumes: Task 6 `resolveSubscriptionBearer(...) (bearer, acctHeader, apiHost string, ok bool)`; Task 7 `Target.Vendor`; Task 5 `VendorCopilotHeaders`.
- Produces:
  - `func provider.WithUpstreamAuthEndpoint(ctx context.Context, endpoint string) context.Context`
  - `func copilotInitiatorFromBody(fineFlavor string, body []byte) string` and `func copilotInitiatorFromRequest(req inference.Request) string` (both return `"user"` or `"agent"`), `func withCopilotInitiator(ctx context.Context, v string) context.Context`.

- [ ] **Step 1: Write failing tests:**
  - `TestCopilotInitiatorFromBody` table: Messages last user turn `[{type:text}]` → user; `[{type:tool_result},{type:text,"<system-reminder>…"}]` → agent; Responses input ending `function_call_output` then a `message` role user with `input_text` context → agent; ending with a plain user message after an earlier `function_call_output` turn that was answered → user; chat-completions ending `role: tool` → agent; malformed JSON → user.
  - `TestCopilotInitiatorFromRequest`: same cases through the neutral `inference.Request`.
  - `TestMultiplexerEndpointOverride` (provider): ctx override `https://api.business.githubcopilot.com` + target `Endpoint ""` → client sees the override; no override → target endpoint unchanged.
  - `TestCopilotDispatchHeadersAndHost` (gateway, stub upstream on a test host accepted via an injectable allowlist hook for tests only, or via `rewriteTransport`): a Messages passthrough reaches `POST {host}/v1/messages` with `Authorization: Bearer <copilot bearer>`, `Copilot-Integration-Id: vscode-chat`, `Editor-Version` from the setting, a UUID `X-Request-Id`, `X-Initiator: agent` for a tool-result turn; **no** `chatgpt-account-id`; the client's `anthropic-beta` forwarded.
  - `TestCopilotDispatchResponsesBarePath`: Codex Responses passthrough → upstream path `/responses`.
  - `TestCopilotDispatchChatNoV1`: Gemini row → `/chat/completions`.
  - `TestCopilotDispatchFailsClosedWithoutHost`: bearer resolution fails → upstream stub receives **no** request carrying a bearer (the target with empty endpoint must not be dialed with credentials).
  - `TestOpenAISubscriptionStillGetsAccountHeader`: an OpenAI subscription target still carries `chatgpt-account-id`.
- [ ] **Step 2: Run** `go test ./internal/gateway/ ./internal/provider/ -run 'Copilot|EndpointOverride|StillGetsAccountHeader' -v` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** → PASS; `go test ./internal/gateway/ ./internal/provider/` → PASS.
- [ ] **Step 5: Commit** `feat(gateway): dispatch copilot targets to the account host with copilot headers`.

### Task 9: Response hygiene and stated cost

**Files:**
- Create: `gateway/backend/internal/gateway/copilot_stream_filter.go`
- Modify: `gateway/backend/internal/gateway/native_passthrough.go` (`nativeCopier` :1636 / `relayChunk` :1725, wiring at ≈1368 beside `agentErrors`; non-stream bounded body read for Copilot like `relayDecisionsResponse`; `mergePassthroughUsage` :2035)
- Modify: `gateway/backend/internal/inference/types.go` (`Usage` :82 add `VendorCostUSD *float64`)
- Modify: `gateway/backend/internal/provider/anthropic_messages.go` (`scanStream` :272), `openai_responses.go` (`scanStream` :178), `openai_compatible.go` (`completeStreamAttempt` :713) — for a Copilot target keep reading to EOF after the terminal event and parse `copilot_usage`; non-stream parsers read the top-level field
- Create: `gateway/backend/internal/provider/copilot_usage.go`
- Modify: `gateway/backend/internal/gateway/inference_complete.go` (`recordUsage` :798 → `Event.VendorCostUSD`)
- Test: `gateway/backend/internal/gateway/copilot_stream_filter_test.go`, `gateway/backend/internal/provider/copilot_usage_test.go`, `gateway/backend/internal/gateway/vendor_copilot_usage_test.go`

**Interfaces:**
- Consumes: Task 2 `usage.Event.VendorCostUSD`; Task 7 `Target.Vendor`.
- Produces:
  - `type CopilotUsage struct { InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens int64; CostUSD float64 }`; `func provider.ParseCopilotUsage(raw json.RawMessage) (CopilotUsage, bool)` (cost = `total_nano_aiu / 1e9 * 0.01`).
  - `type copilotStreamFilter struct{…}`; `func newCopilotStreamFilter(fineFlavor string) *copilotStreamFilter`; `push(chunk []byte) []byte`; `flush() []byte`; `usage() (provider.CopilotUsage, bool)` — buffers to the blank-line event boundary, drops an event whose data object's only key is `copilot_usage`, drops `data: [DONE]` when `fineFlavor == "anthropic_messages"`, passes everything else byte-identical.
  - `func stripCopilotUsageField(body []byte) ([]byte, provider.CopilotUsage, bool)` for non-stream JSON.

- [ ] **Step 1: Write failing tests:**
  - `TestCopilotStreamFilterDropsUsageEvent`: the spike's Messages tail (`content_block_stop`, `message_delta`, `copilot_usage` event, `message_stop`, `data: [DONE]`) → output has no `copilot_usage`, no `[DONE]`, all other events byte-identical; `usage().CostUSD ≈ total_nano_aiu/1e11`.
  - `TestCopilotStreamFilterSplitAcrossChunks`: same stream fed in 7-byte chunks → identical output and usage.
  - `TestCopilotStreamFilterOneChunk`: `message_stop` + usage event + `[DONE]` in one chunk → correct.
  - `TestCopilotStreamFilterKeepsDoneOnChat`: `fineFlavor = openai_chat` → `[DONE]` kept.
  - `TestStripCopilotUsageField`: spike non-stream Messages body → field removed, JSON otherwise equal (compare decoded maps), usage parsed.
  - `TestParseCopilotUsage`: spike `gpt-5.3-codex` sample (`total_nano_aiu 10500000`) → `CostUSD == 0.000105`, input 12, output 6.
  - `TestCopilotTranslateReadsUsageAfterTerminal` (provider, each of the three clients): stub stream with `copilot_usage` after the terminal event → returned `Usage.VendorCostUSD` set; a non-Copilot target still stops at the terminal event (no extra read).
  - `TestCopilotPassthroughRecordsStatedCost` (gateway): passthrough to a stub → recorded `usage.Event.VendorCostUSD` equals the stated cost; client body has no `copilot_usage`, and the client's response headers contain no `x-copilot-*` / `x-github-*`.
  - `TestCopilotAnswerWithoutUsageRecordsNilCost`: stub without `copilot_usage` → `VendorCostUSD == nil`.
- [ ] **Step 2: Run** `go test ./internal/gateway/ ./internal/provider/ -run 'Copilot' -v` → FAIL.
- [ ] **Step 3: Implement**; wire the filter only when `target.Vendor == routing.VendorGitHubCopilot`; it runs before `writeChunk`, and its captured usage is merged where `mergePassthroughUsage` merges.
- [ ] **Step 4: Run** → PASS; `go test ./internal/gateway/ ./internal/provider/ ./internal/inference/` → PASS.
- [ ] **Step 5: Commit** `feat(gateway): strip copilot_usage and record copilot's stated cost`.

### Task 10: Stored cost as the Copilot vendor cost

**Files:**
- Modify: `gateway/backend/internal/usage/query.go` (`VendorTokenBucket` :213 add `StatedCostUSD float64; StatedCostRows int64`), `gateway/backend/internal/store/sqlite_usage.go` (`VendorTokenSums` :1237 sums `vendor_cost_usd` and counts non-null), `gateway/backend/internal/usage/recorder.go` (memory `VendorTokenSums` :732)
- Modify: `gateway/backend/internal/portal/service_vendor_cost.go` (`priceRow` :92, `rowCost` :121, `priceBucket` :338)
- Test: `gateway/backend/internal/portal/service_vendor_copilot_cost_test.go`; extend the store `VendorTokenSums` conformance test

**Interfaces:**
- Consumes: Task 2 column; Task 9 recorded values.
- Produces: for a Copilot account, row `VendorCost` = stored USD (converted to the viewer currency as other USD costs are), `VendorCostMethod = "stated"`; buckets add `StatedCostUSD` and price only the rows without a stated cost through the price table.

- [ ] **Step 1: Write failing tests:**
  - `TestVendorTokenSumsStatedCost` (store conformance, three drivers): two Copilot events with costs 0.01 and 0.02 and one with nil → bucket `StatedCostUSD 0.03`, `StatedCostRows 2`, token sums unchanged.
  - `TestCopilotRowCostIsStated`: a Copilot usage row with `VendorCostUSD 0.000105` → `VendorCost` equals it (USD viewer), method `"stated"`, no price-table lookup (fake table panics if asked).
  - `TestCopilotRowWithoutStatedCostFallsBack`: nil → price-table estimate as for other subscriptions.
  - `TestCopilotCostLimitBlocks`: a total cost limit of USD 0.02 on the account, stored costs summing 0.03 → `vendorCostGate` refuses the next request.
  - `TestOtherVendorsCostUnchanged`: an OpenAI subscription row's cost identical before and after (golden value from the existing test fixtures).
- [ ] **Step 2: Run** `go test ./internal/portal/ ./internal/store/ ./internal/usage/ ./internal/gateway/ -run 'StatedCost|CopilotRowCost|CopilotCostLimit|OtherVendorsCost' -v` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** with the Postgres DSN → PASS; full packages → PASS.
- [ ] **Step 5: Commit** `feat(cost): copilot's stated per-request cost is its vendor cost`.

### Task 11: Allow-overage switch and the credits block

**Files:**
- Modify: `gateway/backend/internal/portal/service_vendor_sharing.go` (new `SetVendorAccountAllowOverage` beside `SetVendorAccountDecisionEmulation` :159), `gateway/backend/internal/portal/api.go` (:310, hand-edited interface), `gateway/backend/internal/portal/service_vendor_accounts.go` (`VendorAccountDTO` :132 add `AllowOverage bool \`json:"allow_overage"\``; the DTO field-set test)
- Modify: `gateway/backend/internal/gateway/portal_vendor_account_endpoints.go` (`routeVendorAccountSubpath` :223 `allow-overage`, handler like :553, error rows)
- Modify: `gateway/backend/internal/routing/vendor_copilot.go`, `gateway/backend/internal/routing/resolver.go` (`resolveVendorAccount` :1252 per-account loop), `gateway/backend/internal/routing/resolver_vendor_group.go` (`vendorGroupCandidate` :119)
- Regenerate: `go generate ./internal/tracing/`
- Test: `gateway/backend/internal/portal/service_vendor_allow_overage_test.go`, `gateway/backend/internal/gateway/portal_vendor_account_allow_overage_test.go`, `gateway/backend/internal/routing/vendor_copilot_test.go`

**Interfaces:**
- Consumes: Task 2 `AllowOverage`, `UpdateVendorAccountAllowOverage`, `VendorAccountUsage.Overage`; Task 6 snapshot.
- Produces:
  - `PUT /api/portal/vendor-accounts/{id}/allow-overage` `{enabled}`; `SetVendorAccountAllowOverageRequest{Enabled *bool}`; `func (s *Service) SetVendorAccountAllowOverage(ctx context.Context, principal auth.Token, id string, req SetVendorAccountAllowOverageRequest) (VendorAccountDTO, error)`; non-owner → 403/404 as the decision-emulation precedent; non-Copilot → `400 vendor_account.allow_overage_unsupported`.
  - `func CopilotCreditsExhausted(acc VendorAccount, u VendorAccountUsage, hasUsage bool, now time.Time) bool` — true iff Copilot, `hasUsage`, `u.SpendUsedPct >= 100` (or `SpendRemaining` parses `<= 0`), `u.CreditStatus != "unlimited"`, `u.SpendResetAt == nil || now.Before(*u.SpendResetAt)`, and (`!acc.AllowOverage || u.Overage == VendorOverageNotPermitted`).
  - Resolver: an exhausted Copilot account is skipped like an unusable account (falls through to the next account / standard path); a group candidate gets `Usable = false` with `VendorBlockCredits` and `FreeAt = SpendResetAt`.

- [ ] **Step 1: Write failing tests:**
  - `TestCopilotCreditsExhausted` table: remaining 0 + allow off → true; remaining 0 + allow on + permitted → false; remaining 0 + allow on + not_permitted → true; remaining 0 + reset date passed → false (**Review Focus 4**); remaining 100 → false; no usage → false; unlimited → false; non-Copilot account → false.
  - `TestResolveSkipsExhaustedCopilot`: two Copilot accounts serving the same model, first exhausted → target is the second; only one, exhausted → `routing.no_model_route` (or self-hosted fallback when present).
  - `TestVendorGroupSkipsExhaustedCopilotMember`: group with exhausted member first → second member chosen; block category `credits`, `FreeAt` = reset date.
  - `TestSetVendorAccountAllowOverage`: owner toggles on/off → DTO `allow_overage`; a second user → forbidden; OpenAI account → unsupported; HTTP round trip `PUT …/allow-overage` → 200 with the DTO.
  - `TestVendorAccountDTOFieldSet`: updated with `allow_overage`.
- [ ] **Step 2: Run** `go test ./internal/routing/ ./internal/portal/ ./internal/gateway/ -run 'CreditsExhausted|ExhaustedCopilot|AllowOverage|DTOFieldSet' -v` → FAIL.
- [ ] **Step 3: Implement**; the per-account usage read in the resolver uses the existing `VendorAccountUsageByID` and runs only for Copilot accounts.
- [ ] **Step 4: Run** → PASS; `go test ./internal/routing/ ./internal/portal/ ./internal/gateway/` → PASS.
- [ ] **Step 5: Commit** `feat(vendor): per-account allow-overage switch and copilot credits block`.

---

## Phase 5 — Portal UI

### Task 12: GitHub Copilot in the "Anbieter" pages

**Files:**
- Modify: `gateway/frontend/src/api/vendorAccounts.ts` (`VendorAccountVendor` :41 add `'github_copilot'`; `VendorAccount` :105 add `allow_overage: boolean`; client method `setVendorAccountAllowOverage(id, enabled)` beside :557)
- Modify: `gateway/frontend/src/components/VendorAccountsView.tsx` (`VENDORS` :54, `createAuthType` :257, vendor select :598-613, auth-type block :614-644, share panel :954-969, connect mount :1063-1075)
- Modify: `gateway/frontend/src/components/VendorSubscriptionConnect.tsx` (hide code paste :340-403 for Copilot; device section :405 for `openai` **or** `github_copilot`; Copilot import guide instead of Claude/Codex guides; no file picker for Copilot)
- Modify: `gateway/frontend/src/components/VendorDeviceConnect.tsx` (vendor-neutral intro text by vendor)
- Create: `gateway/frontend/src/components/VendorAccountAllowOveragePanel.tsx` (pattern `VendorAccountDecisionEmulationPanel.tsx`)
- Create: `gateway/frontend/src/components/VendorCopilotNotice.tsx` (experimental/ToS warning, shown in the create form when Copilot is picked and on the account detail)
- Modify: `gateway/frontend/src/components/VendorAccountUsagePanel.tsx` (`SUBSCRIPTION_USAGE_VENDORS` :27), `VendorAccountUsageRows.tsx` (credit row label "AI credits", overage line), `components/shared/vendorLabel.ts`, `components/shared/vendorAccountAccess.ts` (`showSharePanel` false + reason for Copilot), `components/shared/format.ts` (error codes `vendor_account.not_shareable`, `connect_no_copilot_seat`, `code_flow_unsupported`, `allow_overage_unsupported`), `i18n.ts` (de :4357+ / en :9502+)
- Test: `VendorAccountsView.test.tsx`, `VendorAccountsView.sharing.test.tsx`, `VendorAccountUsageRows.test.tsx`, `shared/vendorLabel.test.ts`, `shared/vendorAccountAccess.test.ts`, `VendorAccountAllowOveragePanel.test.tsx` (new)

**Interfaces:**
- Consumes: Task 1/5/11 HTTP surface and error codes; DTO `allow_overage`.

- [ ] **Step 1: Write failing tests** (both locales, as the existing describes do):
  - create form: picking "GitHub Copilot" hides the auth-type select, submits `auth_type: "subscription"`, shows the Copilot notice.
  - connect: a Copilot account shows the device panel and the import form, not the code-paste section and not the file picker; import posts `{access_token}`; error `vendor_account.connect_no_copilot_seat` renders its message.
  - sharing: a Copilot account shows the "personal seat, cannot be shared" notice and no raise control.
  - allow overage: owner sees the checkbox unchecked by default; toggling calls `setVendorAccountAllowOverage(id, true)` and re-renders checked; a non-owner never sees it; non-Copilot accounts never see it.
  - usage: a Copilot snapshot `{spend_limit:"1900", spend_remaining:"1900", spend_unit:"credits", overage:"permitted"}` renders "0 / 1900 AI credits" (de/en wording per i18n), the reset date, and an overage line; the refresh button is visible.
  - `vendorLabel(t, 'github_copilot')` → "GitHub Copilot".
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run src/components/VendorAccountsView.test.tsx src/components/VendorAccountsView.sharing.test.tsx src/components/VendorAccountUsageRows.test.tsx src/components/VendorAccountAllowOveragePanel.test.tsx src/components/shared` → FAIL.
- [ ] **Step 3: Implement**; the usage DTO needs `overage` / `overage_used` added in the backend `VendorAccountUsageDTO` (`service_vendor_accounts.go` :63-77) — include that backend change and its DTO test in this task.
- [ ] **Step 4: Run** `npm run format:check && npm run lint && npm run build && npm test` → all PASS; `cd ../backend && go test ./internal/portal/` → PASS.
- [ ] **Step 5: Commit** `feat(portal-ui): github copilot vendor accounts`.

---

## Phase 6 — Decisions and images (last; cut if the live check fails)

Before starting this phase: run the live check of Task 15 steps 1-3 (chat) with the user. Then probe one `/v1/decisions`, one `/v1/systemone` and one image generation against the real seat (a throwaway request through a local build is enough). If an endpoint fails in a way the design cannot absorb, drop its task, note it in the PR, and file a follow-up issue.

### Task 13: Copilot decision models

**Files:**
- Modify: `gateway/backend/internal/routing/vendor_copilot.go` (`CopilotRowServedFlavors` adds `decisions`), `gateway/backend/internal/routing/vendor_decisions.go` (`IsVendorDecisionModel` :50 admits Copilot rows with decisions/systemone endpoints; new `IsVendorSystemOneModel`), `gateway/backend/internal/routing/resolver.go` (`Target` add `VendorSystemOneModel bool`; `vendorAccountUsable` :1329 admits Copilot for decision requests; `vendorAccountModelTarget` decision branch for Copilot)
- Modify: `gateway/backend/internal/gateway/decisions_handler.go` (`decisionVerdicts` :271 returns `(target.VendorSystemOneModel, target.VendorDecisionModel)` for vendor targets)
- Modify: `gateway/backend/internal/portal/service_vendor_listing.go` (`overlayVendorDecisionFlags` :361: `Decision` for systemone rows **and** decisions rows (translate route), `DecisionOpenAI` only for `/v1/decisions` rows), `gateway/backend/internal/portal/service_model_offering.go` (`addVendorDecisionCandidates` :348)
- Test: `gateway/backend/internal/routing/vendor_copilot_test.go`, `gateway/backend/internal/gateway/vendor_copilot_decisions_test.go`, `gateway/backend/internal/portal/service_vendor_copilot_listing_test.go`

**Interfaces:**
- Produces: Copilot decision targets — `/v1/decisions` row: `withVendorDecisionRoute` (Decisions passthrough, System One translate); `/v1/systemone` row: `Target{… APIFlavors: [decisions], SystemOneMode: passthrough, DecisionsMode: <translate if ADR-098's translator applies to a vendor target, else disabled>, VendorSystemOneModel: true}`; `Provider: ProviderVendorOpenAI`, `OpenAIPathPrefix: OpenAIPathPrefixNone`, Copilot common fields.

- [ ] **Step 1: Write failing tests:** `TestCopilotDecisionTargets` (both rows × both endpoints, modes as above); `TestCopilotDecisionRequestAdmitted` (decision request reaches a Copilot account; an OpenAI subscription without emulation still refused); `TestCopilotDecisionRelay` (stub: `/v1/decisions` passthrough path and headers; `/v1/systemone` passthrough; `copilot_usage` stripped from the buffered body, cost recorded); listing: `/v1/systemone/models` lists both Copilot decision models, `/api/portal/models` flags `decision`/`decision_openai` per row as above.
- [ ] **Step 2: Run** `go test ./internal/routing/ ./internal/gateway/ ./internal/portal/ -run 'CopilotDecision' -v` → FAIL.
- [ ] **Step 3: Implement**; reuse `stripCopilotUsageField` in `relayDecisionsResponse`.
- [ ] **Step 4: Run** → PASS; full packages → PASS.
- [ ] **Step 5: Commit** `feat(vendor): copilot decision models`.

### Task 14: Copilot image model

**Files:**
- Modify: `gateway/backend/internal/routing/vendor_decisions.go` (`vendorCapabilitiesEligible` :97 admits `[image]` / `[image_edit]`), `gateway/backend/internal/routing/resolver.go` (`vendorAccountRoutingEligible` :1366 admits the images flavor; `vendorAccountUsable` admits only Copilot accounts for images; `vendorAccountModelTarget` images branch builds a target only for a Copilot row with the matching images endpoint), `gateway/backend/internal/routing/vendor_copilot.go` (`CopilotRowServedFlavors` adds `openai_images`)
- Modify: `gateway/backend/internal/portal/service.go` (`modelsResponse` :3197 vendor overlay sets `Image` / `ImageEdit` for Copilot image rows; `modelFlavorSets` :5890), `gateway/backend/internal/portal/service_model_offering.go` (images twin of `addVendorDecisionCandidates`)
- Modify: `gateway/backend/internal/gateway/images_handler.go` / `images_edit_handler.go` (Copilot targets: JSON body cost extraction via `stripCopilotUsageField` before relay; multipart edits relayed unchanged), `gateway/backend/internal/gateway/vendor_cost_gate.go` (:160 the gate now sees image requests for Copilot; confirm it uses the stated-cost path)
- Test: `gateway/backend/internal/routing/vendor_copilot_test.go`, `gateway/backend/internal/gateway/vendor_copilot_images_test.go`, `gateway/backend/internal/portal/service_vendor_copilot_listing_test.go`

**Interfaces:**
- Produces: Copilot image target — `Provider: ProviderVendorOpenAI`, `OpenAIPathPrefix: OpenAIPathPrefixNone`, `APIFlavors: [openai_images]`, Copilot common fields; generations → `{host}/v1/images/generations`, edits → `{host}/v1/images/edits`.

- [ ] **Step 1: Write failing tests:** `TestVendorImagesOnlyCopilot` (an images request with an OpenAI api-key and an Anthropic account present → never routed to them; Copilot image row → routed); `TestCopilotImageGenerationRelay` (stub path, headers, cost recorded from `copilot_usage`, field stripped; image billing quantity still set); `TestCopilotImageEditMultipartIntact` (byte-identical multipart body including boundary reaches the stub); listing `image` and `image_edit` true for `gpt-image-2.5-flare`, false for chat rows.
- [ ] **Step 2: Run** `go test ./internal/routing/ ./internal/gateway/ ./internal/portal/ -run 'VendorImagesOnlyCopilot|CopilotImage' -v` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** → PASS; full packages → PASS.
- [ ] **Step 5: Commit** `feat(vendor): copilot image model`.

---

## Phase 7 — Documentation and acceptance

### Task 15: Live acceptance on the operator's seat (with the user)

Needs a running local gateway built from the branch, the user's portal session, and the user present for the device login. No code changes unless a defect is found (then: fix with a test in the owning task's files, commit `fix(vendor): …`).

- [ ] **Step 1:** Create a GitHub Copilot account in the portal, connect by device flow; confirm `active`, plan shown, models listed with display names.
- [ ] **Step 2:** Claude Code via `gateway-connect` → `claude-sonnet-5.5`: a turn with a tool call; confirm passthrough (gateway log), thinking visible, cache read tokens on the second turn, cost recorded, no `copilot_usage` in the client's stream (`claude -p --output-format stream-json`).
- [ ] **Step 3:** Codex → `gpt-5.3-codex`: a turn with a tool call (passthrough). Claude Code → a GPT model and a Gemini model (translate). Portal chat on one model per wire.
- [ ] **Step 4:** Usage card vs github.com's own Copilot usage page: credits used and reset date agree.
- [ ] **Step 5:** Force a re-exchange (set the stored expiry into the past via a test-only path, or wait), confirm the next request succeeds.
- [ ] **Step 6:** Phase 6 checks (one `/v1/decisions`, one `/v1/systemone`, one image) if not cut.
- [ ] **Step 7:** Revoke the grant on github.com → next request flips the account to `needs_reconnect`.
- [ ] **Step 8:** Record the results (pass/fail per step, no tokens, no host names) for the PR body.

### Task 16: Fold into the architecture docs, remove branch-local files

**Files:**
- Modify: `docs/architecture/cross-cutting/external-vendor-accounts.md` (intro, §1 vendor list, §2, §3 connect/refresh/validation for Copilot, §4 served-flavor table + Copilot per-row rule, §5 usage/stated cost/overage, §6 discovery with endpoints, §8 sharing matrix: Copilot never shared, §10 Copilot ToS paragraph and VERIFY-LIVE list)
- Modify: `docs/architecture/09-architecture-decisions.md` (new ADR, number = highest + 1 at this moment; amends ADR-126 for stated cost and ADR-049/060 for "never shared")
- Modify: `docs/architecture/reference/data-model.md` (migration 136 row, history count 135 → 136 also in `cross-cutting/persistence.md` :207 and `11-risks-and-technical-debt.md` :281, vendor tables), `docs/architecture/reference/api-surface.md` (vendor rows: device flow no longer OpenAI-only, `allow-overage`, new error codes, system setting), `docs/architecture/reference/openapi.yaml` (`/allow-overage`, `allow_overage`, usage `overage` fields, vendor enum), `docs/architecture/12-glossary.md` (AI credits)
- Delete: `docs/superpowers/` (spec and plan)

- [ ] **Step 1:** Write the doc changes; ADR records the four decisions (per-row native wire, borrowed client id, stated cost, never shared) with the spike evidence (no host names, no account data).
- [ ] **Step 2: Run** `make lint-docs` → PASS.
- [ ] **Step 3:** `git rm -r docs/superpowers` ; `git diff --name-only origin/main...HEAD | grep -E '^docs/superpowers|implementation-status'` → no output.
- [ ] **Step 4: Run** the full gates: `cd gateway/backend && golangci-lint fmt --diff && golangci-lint run && OP_AI_GATEWAY_TEST_POSTGRES_DSN=… go test -timeout=25m ./...`; `cd ../frontend && npm run format:check && npm run lint && npm run build && npm test` → all PASS; then `make sonar-gate` and judge branch-attributed findings only.
- [ ] **Step 5: Commit** `docs: github copilot subscription vendor in the architecture` and check no commit names an AI assistant (`git log origin/main..HEAD --format=%B | grep -i claude` → empty).
