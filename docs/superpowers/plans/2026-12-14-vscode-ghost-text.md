# VS Code Ghost Text Through the Gateway — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Inline code completions in VS Code come from a gateway model (FIM over a new `/v1/completions`, a chat prompt on the model's native wire, or GitHub Copilot's completion model through the gateway's Copilot vendor), and gateway-connect switches Copilot's own completions off.

**Architecture:** The gateway gains a capability-gated JSON route `POST /v1/completions` that relays FIM requests to llama.cpp/llama-swap `/infill`, Ollama `/api/generate` and Copilot's `<proxy>/v1/engines/<model>/completions`, translating body and answer like the decisions translate path. The VS Code extension registers an `InlineCompletionItemProvider` whose pure completion engine (debounce, cancellation, context, cache, post-processing) calls either that route or the model's chat wire. gateway-connect adds two managed `settings.json` keys.

**Tech Stack:** Go 1.26 (gateway/backend, gateway-connect), TypeScript + vitest (vscode-extension, gateway/frontend), Markdown + OpenAPI docs.

**Spec:** `docs/superpowers/specs/2026-12-14-vscode-ghost-text-design.md` (approved 2026-12-14). Read it first; this plan only adds the decisions the spec leaves to the builder.

## Global Constraints

- Branch `feat/vscode-inline-completions`, worktree `/Users/jlor08/Developer/codex/op-ai-gateway-ghost`. Never commit to `main`.
- Commits and PR text in English; no `Co-Authored-By` or other Claude/AI attribution in commits or PR.
- gateway-connect user-facing text is German. Extension strings: match the nearest existing string's language (guard texts are German, command titles and setting descriptions English).
- New ADR is **ADR-149**; re-check `grep -o "^## ADR-[0-9]*" docs/architecture/09-architecture-decisions.md | tail -1` before writing it and take the next free number if 149 is taken.
- Extension `package.json` version and `gateway-connect/internal/version/version.go` both go `0.3.0` → `0.4.0` (`scripts/check-extension-version.sh` enforces equality); update `vscode-extension/package-lock.json`'s own version too.
- Extension engine floor stays `^1.104.0`; only the stable `InlineCompletionItemProvider` API is used.
- Verdict name `fim`; route error codes exactly: `completions.model_required`, `completions.prompt_required`, `completions.suffix_invalid`, `completions.stream_unsupported`, `completions.upstream_error`; mapping write refusal `mapping.fim_unsupported_kind`.
- FIM-capable effective kinds: `llama_cpp`, `llama_swap`, `ollama` (directly or as a server_agent runtime spec type), plus Copilot completion vendor rows.
- `/v1/completions` never streams to the client (`stream: true` → 400).
- Request body cap for `/v1/completions`: 32 MiB (`32 << 20`), `413 request.body_too_large` above.
- Extension defaults: completion model `""` (off); `opAiGateway.completions.enable` default `{"*": true, "plaintext": false, "markdown": false, "scminput": false}`; debounce 250 ms; prefix ≤ 6000 chars, suffix ≤ 2000 chars; `max_tokens` 128 (FIM) / 256 (chat).
- gateway-connect managed keys added: `github.copilot.enable` → `{"*": false}`, `github.copilot.nextEditSuggestions.enabled` → `false`.
- After each task: `docs/implementation-status.md` on the branch says what is done and what is next.
- Go changes must pass `golangci-lint fmt --diff` and `golangci-lint run` for the touched module (CI runs gofumpt/gocritic); frontend/extension changes must pass `npm run format:check`, `npm run lint`, `npm test`, `npm run build`.
- New Go packages: none are planned. If one appears, add it to `internal/archtest` `allowedDeps` and run `go test ./internal/archtest/`.

## Review Focus

1. Cursor in the middle of a line (text after the cursor): the ghost text must not repeat the rest of the line — pinned in Task 7 (`cleanCompletion` drops the duplicated tail).
2. A huge file or a model with a small `context_length`: prefix/suffix are cut so the request fits; no 400 from the upstream for context overflow — pinned in Task 7 (`extractContext` with `maxPromptChars`).
3. A mapping marked `fim: yes` whose upstream model has no FIM tokens (llama.cpp answers 4xx/5xx): the client gets the upstream status with `completions.upstream_error`, the usage row is written, and the extension shows one status-bar warning instead of a notification per keystroke — pinned in Task 4 (handler upstream-error test) and Task 7 (engine `onError` throttling test).
4. The gateway token is rejected while the user types: one sign-in offer, not one per keystroke, and the engine stops requesting until the model list refreshes — pinned in Task 7 (engine 401 test) and Task 8 (provider uses the existing deduplicated `offerSignIn`).
5. A Copilot account whose stored token set predates this change (no `proxy_host`): the first completions dispatch re-exchanges once and then works; if the exchange still names no valid proxy host, the request fails closed and chat on that account keeps working — pinned in Task 5.

---

## Phase 1 — ADR and gateway FIM route (local backends)

### Task 1: ADR-149 and ADR-147 amendment

**Files:**
- Modify: `docs/architecture/09-architecture-decisions.md` (new ADR after ADR-148; "Amended by" paragraph at the end of ADR-147 like the ADR-148 one)

- [ ] **Step 1:** Write ADR-149 "VS Code ghost text comes from a gateway model: FIM over a capability-gated `/v1/completions`, a chat prompt in the extension, or Copilot's completion model through the Copilot vendor; gateway-connect switches Copilot's own completions off". Sections Context / Decision / Rejected / Consequence in the house style; content = the spec's Findings, Design and Approaches (approach 1 and 3 and "redirecting Copilot's completion URL" under Rejected; "Copilot silent while signed in is read from the bundle, not run" and "llama-swap `/infill` per its source" under Consequence). Link targets that later tasks create (§3.12 in compatibility-and-inference) may be written now; Task 12 makes them resolve.
- [ ] **Step 2:** Add to ADR-147 the paragraph "**Amended by ADR-149** (ghost text). …" (two sentences: Extension mode serves ghost text and is the recommended mode; both modes switch Copilot's completions and NES off).
- [ ] **Step 3:** Commit `docs(adr): ADR-149 VS Code ghost text through the gateway`.

### Task 2: Capability `fim` — verdict, derivation, mapping write check

**Files:**
- Modify: `gateway/backend/internal/routing/store.go` (constant + doc comment next to `CapabilityRealtime` ~:1988; `capabilityRowsSatisfy` ~:2060 / `candidateCapable` ~:2003 in `resolver.go` for the derivation)
- Modify: `gateway/backend/internal/portal/service_applications.go` (`normalizeCapabilityVerdicts` ~:3510: kind check)
- Test: `gateway/backend/internal/routing/resolver_capability_gate_test.go`, `gateway/backend/internal/portal/service_mapping_capability_verdicts_test.go`

**Interfaces:**
- Produces: `routing.CapabilityFIM = "fim"`; `routing.CapabilityOllamaInsert = "insert"`; `routing.FIMKinds` (set of effective kinds `llama_cpp`, `llama_swap`, `ollama`) and `func routing.KindServesFIM(kind string) bool`; the derivation is used by `filterCapable` and by the listing fold in Task 3 through one exported predicate `func routing.SatisfiesFIM(rows []MappingCapability) bool` (use the actual row type name of the capability rows).

- [ ] **Step 1: Failing tests**
  - `TestFilterCapableAdmitsFIMYes`: a mapping with row `(fim, yes, manual)` is a candidate for `RequiredCapabilities: ["fim"]`.
  - `TestFilterCapableDerivesFIMFromOllamaInsert`: row `(insert, yes, ollama_api_show)` only → candidate.
  - `TestFilterCapableManualFIMNoOverridesInsert`: rows `(insert, yes, ollama_api_show)` + `(fim, no, manual)` → `routing.ErrModelNotCapable`.
  - `TestFilterCapableIgnoresInsertFromOtherSource`: `(insert, yes, manual)` alone → not capable.
  - `TestUpdateMappingFIMYesRefusedOnUnsupportedKind`: PATCH `capability_verdicts: {"fim":"yes"}` on a `vllm` mapping → error code `mapping.fim_unsupported_kind`; on `llama_cpp`, `llama_swap`, `ollama` and a `server_agent` mapping whose spec type is `llama_cpp` → stored. `"no"` and `""` are accepted on every kind.
- [ ] **Step 2:** Run `cd gateway/backend && go test ./internal/routing/ ./internal/portal/ -run 'FIM' -count=1` → FAIL (undefined constants / wrong verdicts).
- [ ] **Step 3:** Implement. Derivation reads like the `image_edit` derivation (find it via `grep -n image_edit internal/routing/resolver.go`). The kind check uses `routing.EffectiveMappingKind` exactly as the reasoning kind check does; map the error to HTTP 400 in `internal/gateway/portal_mapping_endpoints.go` next to `mapping.reasoning_unsupported_kind`.
- [ ] **Step 4:** Re-run the tests → PASS; run `go test ./internal/routing/ ./internal/portal/ -count=1` → PASS.
- [ ] **Step 5:** Commit `feat(gateway): fim capability verdict with Ollama insert derivation`.

### Task 3: Listing — `capabilities.fim`, `api` gains `completions`, mapping form control

**Files:**
- Modify: `gateway/backend/internal/portal/service.go` (`ModelDTO` ~:1654 add `FIM bool \`json:"fim"\``; fold with `verdictYesFlagsByName`-style logic over `routing.SatisfiesFIM`; groups `groupCapabilityFlags`; alias inheritance ~:3716)
- Modify: `gateway/backend/internal/portal/model_native_api.go` (constant `NativeAPICompletions = "completions"`)
- Modify: `gateway/backend/internal/gateway/server.go` (`openAIModelItem` ~:2175: `capabilities.fim` for `/v1/models` only — not via the shared `modelCapabilities`, which LM Studio's listing also uses; `modelAPIs` ~:2213 appends `completions` for FIM rows)
- Modify: `gateway/frontend/src/components/MappingForm.tsx` (capability seed ~:407, control list ~:540, `SelectField` next to realtime ~:1016), `gateway/frontend/src/i18n.ts` (de + en: `mappingFimCapable`, `mappingFimCapableUnknownHint`)
- Test: `gateway/backend/internal/gateway/openai_models_context_test.go` (or a new `openai_models_fim_test.go`), `gateway/backend/internal/gateway/lmstudio_models_test.go`, `gateway/frontend/src/components/MappingForm.test.tsx`

**Interfaces:**
- Consumes: `routing.SatisfiesFIM` (Task 2).
- Produces: `/v1/models` rows carry `capabilities.fim` (always present, boolean) and, for FIM rows, `"completions"` as the last `api` entry; `native_api` unchanged. Extension (Task 6) reads exactly these keys.

- [ ] **Step 1: Failing tests**
  - `TestOpenAIModelsListsFIM`: a llama_cpp mapping with `fim: yes` → row has `capabilities.fim == true` and `api` ends with `"completions"`; a mapping without → `capabilities.fim == false`, no `completions` in `api`.
  - `TestOpenAIModelsFIMFoldsFailClosed`: a name served by one `fim: yes` mapping and one without → `fim == false`.
  - `TestLMStudioModelsHaveNoFIMKey`: `/api/v1/models` entries have no `fim` key.
  - Frontend: `MappingForm` renders a FIM select with unknown/yes/no, seeds from the row, and sends `capability_verdicts.fim` only when changed (mirror the realtime test).
- [ ] **Step 2:** Run `go test ./internal/gateway/ -run 'FIM|LMStudio' -count=1` and `cd gateway/frontend && npx vitest run src/components/MappingForm.test.tsx` → FAIL.
- [ ] **Step 3:** Implement as listed under Files. `TestListingsAdvertiseExactlyWhatDispatchServes` (served_flavors_parity_test.go) must keep passing.
- [ ] **Step 4:** Re-run → PASS; `npm run format:check && npm run lint && npm run build` in `gateway/frontend` → clean.
- [ ] **Step 5:** Commit `feat(gateway): advertise fim in the model listing and the mapping form`.

### Task 4: `POST /v1/completions` for llama.cpp, llama-swap and Ollama

**Files:**
- Create: `gateway/backend/internal/compat/completions.go` (request parse + per-upstream body builders + answer translators; imports `internal/inference` only)
- Create: `gateway/backend/internal/gateway/completions_handler.go` (handler, shape, routing-failure recorder, relay)
- Create: `gateway/backend/internal/gateway/completions_response.go` (buffered answer relay, modeled on `decisions_response.go`)
- Modify: `gateway/backend/internal/gateway/server.go` (routes next to images ~:1816: `/v1/completions`, `/openai/v1/completions`)
- Modify: `gateway/backend/internal/gateway/native_passthrough.go` (`upstreamPath` FIM branch keyed on `target.EffectiveKind()`; `nativeRelay.completionsRewrite`; dispatch to `relayCompletionsResponse` beside `decisionsRewrite`)
- Modify: `gateway/backend/internal/gateway/session_extract.go` (`endpointCompletions`)
- Modify: `gateway/backend/internal/provider/ollama.go` (`func (c *OllamaClient) ProxyNative(...)` delegating to `doNativeProxy`, same signature as `OpenAICompatibleClient.ProxyNative`)
- Test: `gateway/backend/internal/compat/completions_test.go`, `gateway/backend/internal/gateway/completions_handler_test.go`, `gateway/backend/internal/gateway/native_passthrough_test.go`, `gateway/backend/internal/provider/ollama_test.go`

**Interfaces:**
- Consumes: `routing.CapabilityFIM`, `routing.KindServesFIM` (Task 2).
- Produces:
  - `type compat.CompletionsRequest struct { Model, Prompt, Suffix string; MaxTokens *int; Temperature, TopP *float64; Stop []string }`
  - `func compat.ParseCompletionsRequest(raw []byte) (compat.CompletionsRequest, *inference.Error)` — owns the four request error codes.
  - `func compat.BuildInfillBody(req compat.CompletionsRequest, upstreamModel string) []byte` → `{"input_prefix","input_suffix","n_predict","temperature","top_p","stop","stream":false,"model"}` (omit absent optionals).
  - `func compat.BuildOllamaGenerateBody(req compat.CompletionsRequest, upstreamModel string) []byte` → `{"model","prompt","suffix","stream":false,"options":{"num_predict","temperature","top_p","stop"}}`.
  - `func compat.TranslateInfillAnswer(body []byte, clientModel, id string, created int64) ([]byte, inference.Usage, error)` and `func compat.TranslateOllamaGenerateAnswer(...)` (same signature) → OpenAI `text_completion` with `finish_reason` `"length"` when llama.cpp `stop_type == "limit"` / Ollama `done_reason == "length"`, else `"stop"`; usage from `tokens_evaluated`/`tokens_predicted` resp. `prompt_eval_count`/`eval_count`.
  - Gateway: `apiFlavorOpenAICompletions = "openai_completions"` (folds to coarse `openai`), `completionsInferenceShape(model string) inferenceShape` with `requiredCapabilities: []string{routing.CapabilityFIM}`.

- [ ] **Step 1: Failing compat tests** — `TestParseCompletionsRequest` table: missing model → `completions.model_required`; blank model → same; prompt array or missing → `completions.prompt_required`; suffix number → `completions.suffix_invalid`; `stream: true` → `completions.stream_unsupported`; `stream: null/false` OK; `stop` string becomes a one-element slice. `TestBuildInfillBody`, `TestBuildOllamaGenerateBody` (exact JSON with and without optionals). `TestTranslateInfillAnswer` (`{"content":" a + b;","stop_type":"eos","tokens_evaluated":12,"tokens_predicted":4}` → text, `finish_reason:"stop"`, usage 12/4/16, `model` = client model), `TestTranslateOllamaGenerateAnswer` (`done_reason:"length"` → `"length"`), malformed body → error.
- [ ] **Step 2:** `go test ./internal/compat/ -run Completions -count=1` → FAIL; implement `completions.go`; → PASS.
- [ ] **Step 3: Failing handler tests** (mirror `images_handler_test.go`):
  - `TestCompletionsRelaysToInfill`: llama_cpp mapping with `fim: yes`, httptest upstream asserts `POST /infill` and the built body; client gets the OpenAI answer; usage row has `provider_path "/infill"` and 12/4 tokens.
  - `TestCompletionsRelaysToLlamaSwapInfillWithModel`: same for llama_swap, body has `model` = provider model.
  - `TestCompletionsRelaysToOllamaGenerate`: ollama mapping, `POST /api/generate`, `stream:false` in body.
  - `TestCompletionsRelaysThroughServerAgent`: server_agent target with spec type `llama_cpp` → path `/infill`.
  - `TestCompletionsRefusesIncapableModel`: mapping without `fim` → 404 `routing.model_not_capable`, usage row written.
  - `TestCompletionsUpstreamErrorKeepsStatus`: upstream 501 → client 501 with code `completions.upstream_error`, usage row written.
  - `TestCompletionsRefusesSessionCookie`, `TestCompletionsAliasRouteSharesTheAuth`, `TestCompletionsBodyLimit` (413), `TestCompletionsRejectsStreamTrue`.
  - `TestUpstreamPathCompletions` in `native_passthrough_test.go`: llama_cpp/llama_swap → `/infill`, ollama → `/api/generate`.
  - `TestOllamaClientProxyNative` in provider tests.
- [ ] **Step 4:** Run `go test ./internal/gateway/ -run 'Completions|UpstreamPathCompletions' -count=1` → FAIL.
- [ ] **Step 5:** Implement. Handler order: method → `requireAnyScope(scopeGatewayUse, scopeLLMInvoke)` → `liftInferenceDeadlines` → `readRawJSONLimit(32<<20)` → `compat.ParseCompletionsRequest` → `runAsPrincipal` → `inferencePreflight(completionsInferenceShape)` → resolve (mirror `resolveImagesTarget`, refuse a target whose `EffectiveKind()` is not FIM-capable with `routing.model_not_capable`) → `proxyNative` with `upstreamBody` from the builder of the target's kind and `completionsRewrite` (client model, request id, created) whose `apply` returns translated body + usage; usage recorded through the same `recordUsage` path decisions uses, `Endpoint: endpointCompletions`. Before writing, verify from llama-swap's source (its README or `proxy/` routes on GitHub) that it proxies `/infill`; if it does not, drop `llama_swap` from `routing.FIMKinds` and its test, and note that in `docs/implementation-status.md`.
- [ ] **Step 6:** Re-run → PASS; `go test ./... -count=1` in `gateway/backend` (background, it is long) → PASS; `go test ./internal/archtest/ -count=1` → PASS; `golangci-lint fmt --diff ./... && golangci-lint run ./...` → clean.
- [ ] **Step 7:** Commit `feat(gateway): POST /v1/completions relays FIM to llama.cpp, llama-swap and Ollama`.

## Phase 2 — GitHub Copilot completion models

### Task 5: Copilot proxy host, completion-model discovery, dispatch and listing

**Files:**
- Modify: `gateway/backend/internal/vendorauth/tokens.go` (`TokenSet.ProxyHost string \`json:"proxy_host,omitempty"\``)
- Modify: `gateway/backend/internal/vendorauth/copilot.go` (`ValidCopilotProxyHost`; `ExchangeCopilotToken` reads `endpoints.proxy`; `parseCopilotModels` keeps `capabilities.type == "completion"` with `Endpoints = []string{CopilotEndpointCompletions}`), `internal/vendorauth/constants.go` (`CopilotEndpointCompletions = "/v1/completions"`, `CopilotGhostIntent = "copilot-ghost"`)
- Modify: `gateway/backend/internal/routing/vendor_copilot.go` (`copilotCompletionsTarget`, `IsVendorCompletionModel`, mirror constant `CopilotEndpointCompletions`), `internal/routing/vendor_decisions.go` (`vendorCapabilitiesEligible`: a request whose capabilities are exactly `[fim]` is eligible for a Copilot account), `internal/routing/resolver.go` (`Target.CopilotCompletions bool`)
- Modify: `gateway/backend/internal/gateway/server.go` (`copilotAuthCtx` ~:2787 uses the proxy host and `Openai-Intent: copilot-ghost` for `target.CopilotCompletions`; `resolveSubscriptionBearer` returns the validated proxy host too), `native_passthrough.go` (`upstreamPath`: `/v1/engines/<ProviderModel>/completions` for `CopilotCompletions`), `compat/completions.go` (`BuildCopilotCompletionsBody`, `TranslateCopilotCompletionsAnswer`)
- Modify: `gateway/backend/internal/portal/service_vendor_listing.go` (completion rows: `kind` `completion`, `FIM` true, only in `?flavors=all`)
- Test: `internal/vendorauth/copilot_test.go`, `internal/routing/vendor_copilot_test.go`, `internal/gateway/completions_handler_test.go`, `internal/gateway/copilot_models_listing_test.go`, `internal/compat/completions_test.go`

**Interfaces:**
- Consumes: Task 4's handler, rewrite and `compat.CompletionsRequest`.
- Produces: `func vendorauth.ValidCopilotProxyHost(raw string) (string, bool)`; `/v1/models?flavors=all` rows `{kind: "completion", api: ["completions"], capabilities: {fim: true, ...}}` for Copilot completion models (Task 6 reads them).

- [ ] **Step 1: Failing tests**
  - `TestValidCopilotProxyHost`: accepts `https://proxy.githubcopilot.com`, `https://proxy.individual.githubcopilot.com`, `https://copilot-proxy.githubusercontent.com`, trailing `/`; refuses http, port, path, query, userinfo, `proxy.evil.com`, `proxy.a.b.githubcopilot.com`, upper case.
  - `TestExchangeCopilotTokenReadsProxyHost`; `TestExchangeCopilotTokenDropsForeignProxyHost` (token still returned, `ProxyHost == ""`, API host kept).
  - `TestParseCopilotModelsKeepsCompletionModels`: `{"id":"gpt-41-copilot","capabilities":{"type":"completion"}}` kept with `Endpoints == ["/v1/completions"]`; a completion model with `policy.state: "disabled"` dropped.
  - `TestCompletionsRoutesCopilotCompletionModel`: vendor Copilot account with that model; upstream httptest stands in for the proxy host; asserts `POST /v1/engines/<upstream>/completions`, `Authorization: Bearer <copilot bearer>`, `Openai-Intent: copilot-ghost`, body `prompt`/`suffix`/`max_tokens`/`n:1`; answer translated; usage row written.
  - `TestCompletionsCopilotWithoutProxyHostReexchangesOnce` and `TestCompletionsCopilotFailsClosedWithoutProxyHost` (Review Focus 5): a stored set without `proxy_host` triggers one exchange; if still none → `provider.ErrUpstreamCredentialUnavailable` path (502/503 as the chat path answers it), and a chat request on the same account still succeeds.
  - `TestCopilotCompletionRowsOnlyInFlavorsAll`: row present in `?flavors=all` with `kind:"completion"`, `api:["completions"]`, `capabilities.fim:true`; absent from the default `/v1/models`.
  - `TestCopilotCompletionRowsNotChatEligible`: a chat request naming the completion model → `routing.model_not_capable` (or the existing "no chat endpoint" refusal).
  - `TestTranslateCopilotCompletionsAnswer`: plain JSON answer and an SSE body (`data: {"choices":[{"text":"a"}]}` … `data: [DONE]`) both collapse to one text; usage from `usage` when present, else zero completion tokens with prompt tokens 0 (no estimate).
- [ ] **Step 2:** Run the new tests → FAIL.
- [ ] **Step 3:** Implement. Send `stream: false` first; the live check (Task 11) decides whether the proxy requires streaming — `TranslateCopilotCompletionsAnswer` accepts both, so only `BuildCopilotCompletionsBody`'s `stream` value may change then. Mark every new Copilot path comment `REVERSE-ENGINEERED / VERIFY-LIVE` like the existing ones.
- [ ] **Step 4:** Re-run → PASS; full `go test ./... -count=1` in `gateway/backend` (background) → PASS; lint clean.
- [ ] **Step 5:** Commit `feat(gateway): serve GitHub Copilot completion models on /v1/completions`.

## Phase 3 — VS Code extension

### Task 6: Model list carries kind and FIM; chat provider keeps chat rows only

**Files:**
- Modify: `vscode-extension/src/gatewayClient.ts` (`GatewayModel.kind: 'chat' | 'completion'`, `GatewayModel.fim: boolean`; `listModels` keeps `kind` `chat` and `completion` rows; NO_WIRE warning only for chat rows; a completion row needs no wire — give it `wire: 'chat_completions'` as a placeholder never used)
- Modify: `vscode-extension/src/provider.ts` (`setModels` keeps `kind === 'chat'` only)
- Test: `vscode-extension/test/gatewayClient.test.ts`, `vscode-extension/test/provider.test.ts`

**Interfaces:**
- Produces: `GatewayModel { …existing; kind: 'chat' | 'completion'; fim: boolean }`; `fim` = `capabilities.fim === true`.

- [ ] **Step 1: Failing tests** — `listModels keeps completion rows with fim`, `listModels reads capabilities.fim`, `completion rows do not trigger the no-wire warning`, `provider lists chat rows only`.
- [ ] **Step 2:** `cd vscode-extension && npx vitest run test/gatewayClient.test.ts test/provider.test.ts` → FAIL; implement; → PASS.
- [ ] **Step 3:** Commit `feat(vscode): read fim and completion rows from the model list`.

### Task 7: Completion engine (pure, no `vscode` import)

**Files:**
- Create: `vscode-extension/src/completions/context.ts`, `postprocess.ts`, `requests.ts`, `engine.ts`
- Test: `vscode-extension/test/completions/context.test.ts`, `postprocess.test.ts`, `requests.test.ts`, `engine.test.ts`

**Interfaces:**
- Consumes: `GatewayClient.request`, `errorText` (gatewayClient.ts); `WIRES` buildRequest/parseStream (move the `WIRES` map from provider.ts to `src/wires/index.ts` so both import it); `bodyLines` (provider.ts → export already exists).
- Produces:
  - `interface CompletionContext { prefix: string; suffix: string; multiline: boolean }`
  - `function extractContext(text: string, offset: number, limits: { maxPrefixChars: number; maxSuffixChars: number; maxPromptChars?: number }): CompletionContext` — cuts at line boundaries; `maxPromptChars` (from `contextLength * 3` chars, minus the output budget) shrinks prefix first, then suffix; `multiline` = text before the cursor on its line is blank.
  - `function cleanCompletion(raw: string, ctx: CompletionContext): string | undefined` — strips a leading/trailing ``` fence block, trailing whitespace, a completion that only repeats the prefix's last line, and the longest tail that equals the start of `ctx.suffix` (the rest of the line or the next line); single-line mode keeps only the first line; returns `undefined` for empty.
  - `function lowestEffort(model: GatewayModel): string | undefined` — lowest of `['off','none','minimal','low','medium','high','xhigh','max']` present in `model.reasoningLevels`.
  - `function fimRequest(model: GatewayModel, ctx: CompletionContext): WireRequest` → `{path: '/v1/completions', body: {model, prompt, suffix, max_tokens: 128, temperature: 0.2, stop: multiline ? ['\n\n'] : ['\n'], stream: false}}`
  - `function chatRequest(model: GatewayModel, ctx: CompletionContext, doc: { path: string; languageId: string }): WireRequest` — `WIRES[model.wire].buildRequest(model, [user turn], [], {system: COMPLETION_SYSTEM_PROMPT, maxTokens: 256, effort: lowestEffort(model)})`; user text = `File: <path>\nLanguage: <languageId>\n\n<prefix><|CURSOR|><suffix>` plus one line saying single-line or multi-line.
  - `class CompletionEngine { constructor(deps: EngineDeps); complete(req: EngineRequest, signal: AbortSignal): Promise<string | undefined> }` with `EngineDeps { client(): Promise<GatewayClient | undefined>; model(): GatewayModel | undefined; onUnauthorized(): void; onError(message: string): void; debounceMs?: number; sleep?(ms: number, signal: AbortSignal): Promise<void> }` and `EngineRequest { text: string; offset: number; path: string; languageId: string; explicit: boolean }`.

- [ ] **Step 1: Failing tests**
  - context: prefix cut at a line boundary when > 6000 chars; suffix cut at 2000; `maxPromptChars` 1000 with a 5000-char prefix → prefix ≤ 1000 chars (Review Focus 2); `multiline` true on a blank line, false after `return `.
  - postprocess: `cleanCompletion(' a + b;\n}', {suffix: '\n}', multiline: false})` → `' a + b;'`; mid-line `prefix 'foo(', suffix 'x)\n'`, raw `'x)'` → `undefined` (Review Focus 1); raw wrapped in ```ts fences → fences stripped; whitespace-only → `undefined`.
  - requests: exact `fimRequest` body; `chatRequest` on a messages model puts the system prompt in `system` and the effort as the lowest level; on a model without levels no effort field.
  - engine: debounce — three `complete` calls 100 ms apart (fake `sleep`) → one `client.request`; a call whose signal aborts during the debounce → no request; abort during fetch → fetch signal aborted, result `undefined`; `explicit: true` skips the debounce; typing-through cache: after a completion `'abc'` at prefix `P`, a request at prefix `P+'a'` returns `'bc'` without a request; 401 → `onUnauthorized` once and no further requests until `model()`/`client()` change (Review Focus 4); 5xx twice within 60 s → `onError` once (Review Focus 3); FIM model (`fim: true`) → `/v1/completions`; chat model → its wire path and the collected text of `text` events (thinking ignored); no model → `undefined` without a request.
- [ ] **Step 2:** `npx vitest run test/completions` → FAIL; implement; → PASS.
- [ ] **Step 3:** `npm run lint && npm run format:check` → clean. Commit `feat(vscode): completion engine with debounce, cache and FIM/chat requests`.

### Task 8: Inline provider, model picker, settings, guard, version

**Files:**
- Create: `vscode-extension/src/inline.ts` (vscode adapter), `vscode-extension/src/completionPicker.ts`
- Modify: `vscode-extension/src/extension.ts`, `vscode-extension/src/guard.ts`, `vscode-extension/package.json` (contributes: `opAiGateway.completions.model`, `opAiGateway.completions.enable`, command `opAiGateway.selectCompletionModel` "OP AI Gateway: Select completion model"; version `0.4.0`; description mentions ghost text), `vscode-extension/package-lock.json`, `vscode-extension/README.md`
- Test: `vscode-extension/test/inline.test.ts`, `vscode-extension/test/completionPicker.test.ts`, `vscode-extension/test/guard.test.ts`

**Interfaces:**
- Consumes: `CompletionEngine` (Task 7), `GatewayModel.kind/fim` (Task 6).
- Produces:
  - `function isLanguageEnabled(enable: unknown, languageId: string): boolean` (Copilot's semantics: language key, else `"*"`, else true).
  - `function pickerItems(models: GatewayModel[], current: string): { id: string; label: string; description: string; picked: boolean }[]` — "Off" first (id `""`), then `fim` models (description `FIM`; Copilot completion rows `Copilot · FIM`), then chat models (description `Chat`), each group in list order.
  - `function copilotCompletionsOn(enable: unknown, nes: unknown): boolean` — true unless `enable["*"] === false` with no language key `true`, and `nes === false`.
  - `DIRECT_COPILOT_COMPLETIONS_HINT` (German): `"Copilots eigene Code-Vervollständigung ist noch an. \`gateway-connect vscode update\` schaltet sie ab."`

- [ ] **Step 1: Failing tests** — `isLanguageEnabled` table (Copilot default object, `scminput` false, unknown language → `*`); `pickerItems` order and `picked`; guard shows the hint only when signed in to Copilot (`checkDirectCopilot` true) and `copilotCompletionsOn` true; signed out → hidden even with completions on.
- [ ] **Step 2:** Run → FAIL; implement:
  - `inline.ts`: `registerInlineCompletionItemProvider({ pattern: '**' }, provider)`; returns nothing when the setting model is `""`, the language is disabled, or the document scheme is `output`/`vscode-scm`; maps `InlineCompletionTriggerKind.Invoke` to `explicit: true`; builds `EngineRequest` from `document.getText()`, `document.offsetAt(position)`, `workspace.asRelativePath(document.uri)`, `document.languageId`; an AbortController tied to the cancellation token; one `InlineCompletionItem(text, new Range(position, position))`.
  - Status bar item (right, priority 48) `$(sparkle) <model name>` / `$(circle-slash) Ghost Text aus`, warning background while the engine's last `onError` is unresolved; click runs the picker. Model gone from the list → status says so, no notification.
  - Picker writes `opAiGateway.completions.model` at `ConfigurationTarget.Global`.
  - `onUnauthorized` reuses `offerSignIn('rejected')`.
- [ ] **Step 3:** Re-run → PASS; `npm test && npm run lint && npm run format:check && npm run build && npx vsce package --no-dependencies` → clean, VSIX built.
- [ ] **Step 4:** Commit `feat(vscode): ghost text from a gateway model (inline provider, picker, status)`.

## Phase 4 — gateway-connect

### Task 9: Copilot completions off in both VS Code modes

**Files:**
- Modify: `gateway-connect/internal/target/vscode/settings.go` (keys, `managedKeys`, `gatewaySettings`, `follow` takes over keys without an entry while active), `switch.go` (`on`: values include the two new keys when the state lacks them), `vscode.go` (choice order and labels, setup/status messages), `gateway-connect/internal/version/version.go` (`0.4.0`), `gateway-connect/README.md`
- Test: `gateway-connect/internal/target/vscode/vscode_test.go` (and `testdata/` goldens if the tests use them)

**Interfaces:**
- Produces: constants `keyCopilotEnable = "github.copilot.enable"`, `keyCopilotNES = "github.copilot.nextEditSuggestions.enabled"`; `msgCopilotCompletionsOn` (German status warning: `"GitHub Copilots eigene Code-Vervollständigung ist an und läuft am Gateway vorbei; \`gateway-connect vscode update\` schaltet sie ab."`).

- [ ] **Step 1: Failing tests**
  - setup (both modes) writes `github.copilot.enable: {"*": false}` and `github.copilot.nextEditSuggestions.enabled: false`, comments and other keys kept; `off` restores a previous `{"*": true, "python": true}` exactly and removes keys that were absent; a key the user changed after setup is left alone on `off`.
  - `update` on a state recorded before this change (fixture without the two keys) takes them over and records the previous values; `on` after an old-state `off` does the same.
  - `status` warns with `msgCopilotCompletionsOn` while either key differs from the gateway value.
  - The setup choice lists `extension` first; its label mentions Ghost Text; BYOK's label says chat only. Setup output (Extension) names the command "OP AI Gateway: Select completion model"; BYOK output says ghost text needs the Extension mode and Copilot's completions are off.
- [ ] **Step 2:** `cd gateway-connect && go test ./internal/target/vscode/ -count=1` → FAIL; implement; → PASS; `go test ./... -count=1`, `golangci-lint fmt --diff ./... && golangci-lint run ./...` → clean; `scripts/check-extension-version.sh` → OK.
- [ ] **Step 3:** Commit `feat(gateway-connect): switch GitHub Copilot's own completions off in both VS Code modes`.

### Task 9b: Supported-program lists (owner request 2026-12-14)

The portal's "Anwendungen anbinden" intro and the READMEs still name only Claude Desktop, Claude Code and Codex; #489 added the Copilot targets without updating them.

**Files:**
- Modify: `gateway/frontend/src/i18n.ts` (`connectIntro`, de ~:3239 and en ~:8461)
- Modify: `README.md` (~:129, ~:307, ~:407), `gateway-connect/README.md` (intro ~:6 and prerequisites ~:28)
- Test: `gateway/frontend/src/components/ConnectAppsSection.test.tsx`

- [ ] **Step 1: Failing test** `shows the supported programs`: the rendered intro (de) contains `GitHub Copilot CLI`, `VS Code` and `Ghost Text`.
- [ ] **Step 2:** Run `npx vitest run src/components/ConnectAppsSection.test.tsx` → FAIL.
- [ ] **Step 3:** New texts, exactly:
  - de: `'gateway-connect verbindet Claude Desktop, Claude Code, Codex, die GitHub Copilot CLI, VS Code (Copilot Chat und Agent-Modus; Ghost Text mit der OP-AI-Gateway-Erweiterung) und die GitHub-Copilot-App (Einrichtung nach Anleitung) mit diesem Gateway. Der Terminal-Befehl lädt Programm und gateway-connect.json herunter und startet es; alternativ beides im Browser herunterladen.'`
  - en: `'gateway-connect connects Claude Desktop, Claude Code, Codex, the GitHub Copilot CLI, VS Code (Copilot Chat and agent mode; ghost text with the OP AI Gateway extension) and the GitHub Copilot app (set up by following printed steps) to this gateway. The terminal command downloads the program and gateway-connect.json and starts it; alternatively download both in the browser.'`
  - READMEs: same program list in their own wording; README.md ~:307 no longer says "the three applications".
- [ ] **Step 4:** Re-run → PASS; `npm run format:check && npm run lint` → clean. The README screenshots do not show this intro text (check `docs/images/`; regenerate only if one does).
- [ ] **Step 5:** Commit `docs: list the GitHub Copilot clients and VS Code ghost text where gateway-connect is offered`.

## Phase 5 — Docs, verification, live check, PR

### Task 10: Reference docs

**Files:**
- Modify: `docs/architecture/reference/api-surface.md` (§1 row for `/v1/completions` + alias; `/v1/models` row: `capabilities.fim`, `api` `completions`, `kind` `completion`; mapping DTO capability list), `docs/architecture/cross-cutting/compatibility-and-inference.md` (new §3.12 "FIM completions" after §3.11; §9.7 table; §10 size table; §13 errors), `docs/architecture/reference/openapi.yaml` (both paths, request/answer schemas), `docs/architecture/reference/data-model.md` (capability names: `fim`, derived from `insert`), `docs/architecture/05-building-block-view.md` §5.6 (inline provider, engine), `docs/architecture/11-risks-and-technical-debt.md` (Copilot proxy reverse-engineered; signed-in silence unverified), `gateway-connect/README.md` (if not done in Task 9), `README.md` feature list if it names VS Code features.
- [ ] **Step 1:** Write; `make lint-docs` → clean (anchors, reachability, openapi `$ref`).
- [ ] **Step 2:** Commit `docs: FIM completions, Copilot completion models and VS Code ghost text`.

### Task 11: Full verification and live check

- [ ] **Step 1:** In the background: `make test-go`, `cd gateway/frontend && npm test && npm run build && npm run format:check && npm run lint`, `cd vscode-extension && npm test && npm run build && npm run lint && npm run format:check`, `make lint`. All green (known flakes per memory: re-run once, do not chase).
- [ ] **Step 2:** Sonar: `make sonar-scan` (worktree: see memory "Sonar-gate fails in a worktree"), then `make sonar-findings && make sonar-branch-findings`; fix branch-attributed findings.
- [ ] **Step 3:** Live check (owner approved): `ollama pull qwen2.5-coder:1.5b`; start the branch gateway with SQLite on a free port (`OP_AI_GATEWAY_DB_DRIVER=sqlite`, data dir under `/tmp/vsx-ghost/gw`, bootstrap token); add an Ollama application + mapping for `qwen2.5-coder:1.5b` with `fim: yes`; `curl /v1/completions` → text; isolated VS Code (`/tmp/vsx-ghost/ud`, `/tmp/vsx-ghost/ext`) with the branch VSIX and a handoff file (or "Sign in"); pick the model → ghost text appears (screenshot); pick it as a chat-path model by clearing `fim` → ghost text appears; usage rows show `/api/generate` and `/api/chat`. Ask the owner to connect their Copilot account to the local gateway by device login; pick the Copilot completion model → ghost text appears; usage row shows the engines path; record whether the proxy needed `stream: true` and adjust Task 5's body builder if so.
- [ ] **Step 4:** Record results (with screenshots in `/tmp/vsx-ghost/`) in `docs/implementation-status.md` and the shared notes folder.

### Task 12: Cleanup and PR

- [ ] **Step 1:** Fold anything durable from `docs/superpowers/` and `docs/implementation-status.md` into `docs/architecture/`; `git rm -r docs/superpowers docs/implementation-status.md`; `git diff --name-only origin/main...HEAD | grep -E 'docs/superpowers|implementation-status'` → empty.
- [ ] **Step 2:** `git fetch origin && git merge origin/main`; re-check ADR number and agent/connect versions for collisions; re-run focused tests.
- [ ] **Step 3:** `grep -ri "co-authored-by\|claude" $(git log --format=%B origin/main..HEAD)`-style check on commit messages → none. Push over SSH; open the PR (English, substantive body); bind it with the ccd_pr tools and enable Auto-fix.
