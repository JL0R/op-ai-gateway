# GitHub Copilot Clients Through the Gateway — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Copilot CLI, VS Code chat/agent (BYOK or own extension) and the GitHub Copilot app use every gateway model through the gateway, set up by `gateway-connect`, gateway-only where the client allows it.

**Architecture:** The gateway's `/v1/models` gains additive metadata (native wire, accepted wires, kind, reasoning) and an opt-in full listing. `gateway-connect` gains targets `copilot-cli`, `vscode` (modes `byok` | `extension`) and `copilot-app`, sharing one catalog package. A TypeScript VS Code extension in `vscode-extension/` is a language-model chat provider that sends each model on its native wire; the agent-builder image builds its VSIX and the gateway serves it.

**Tech Stack:** Go 1.26 (gateway backend, gateway-connect), TypeScript + VS Code extension API (`vscode.lm`), Node 26, `@vscode/vsce`, Docker (agent-builder), GitHub Actions.

**Spec:** `docs/superpowers/specs/2026-12-14-copilot-clients-design.md` (read it; this plan argues from it).

## Global Constraints

- `/v1/models` changes are additive: existing keys, the default row set and their order stay unchanged.
- Wire values, exactly: `messages`, `responses`, `chat_completions`.
- Native wire per backend (spec §1a): vendor Anthropic (API key or subscription) → `messages`; vendor OpenAI API key and OpenAI subscription → `responses`; vendor Gemini → `chat_completions`; Copilot row → its `CopilotChatWire` (`/v1/messages`→`messages`, `/responses`→`responses`, `/chat/completions`→`chat_completions`); local application → `messages` if its `MessagesMode` is `passthrough`, else `responses` if its `ResponsesMode` is `passthrough`, else `chat_completions`. A name whose possible backends (group members, shared vendor/local name, override alias target) disagree gets no native wire. Aliases inherit their target's.
- Generated Claude alias rows (`original_model_id` set) never appear in the Copilot clients' lists.
- Tokens: never in a URL, a command line, a log line or a world-readable file; files gateway-connect writes that hold a token are 0600. VS Code BYOK: gateway-connect never writes the key — VS Code resolves a group's `apiKey` only from its own secret storage (`${input:chat.lm.secret.…}`, set through its model-management UI; spike Task 2 §5). `setup` tells the user to enter the token once there; `update` in BYOK mode prompts for the token (used only to fetch models, never stored) and preserves whatever `apiKey` reference VS Code wrote into the group (ruling R-BYOK, supersedes the owner's plain-text decision, which VS Code does not support).
- `on`/`off` follow the existing per-key `gateway-switch-state.json` pattern (`claudecode/switch.go`); `off` reverts only the keys gateway-connect set; no whole-file restore; no mixed "gateway + GitHub" state.
- Every file write goes through `internal/fsx.Apply` (backup dir, concurrent-edit check, dry run).
- gateway-connect never edits shell startup files.
- gateway-connect user-facing text is German (like the existing targets); repo text (docs, commits, code comments) is English.
- New dependencies must be AGPL-3.0-compatible (`docs/architecture/cross-cutting/licensing.md`).
- Commits carry no co-author trailer and do not name Claude.
- Scope: chat and agent only — no inline completions, no embeddings, no Remote/WSL/Codespaces VS Code in this version.
- Extension identity: publisher `op-ai-gateway`, name `op-ai-gateway`, id `op-ai-gateway.op-ai-gateway`, LM vendor id `op-ai-gateway`, display name `OP AI Gateway`; its `package.json` version equals `gateway-connect/internal/version/version.go` `Version`.
- Ruling: no `X-OP-Client` header — the gateway records no client label today, and the spec adds the header only if one exists.
- Ruling: `max_output_tokens` is not emitted in this plan — no gateway row carries an output limit today (`portal.ModelDTO` has none); clients use per-wire defaults. Revisit when a source exists.

## Review Focus

1. A name served by a group whose members sit on different wires: native wire must be absent, and the extension must then send chat completions (Task 3, Task 11 tests).
2. User comments and unrelated keys in VS Code `settings.json` (JSONC with comments and trailing commas) survive `setup`/`on`/`off` byte-for-byte outside the managed keys (Task 8 test).
3. `gateway-connect copilot-cli off` after the user edited `providers.json` by hand (added their own provider): their provider survives (Task 7 test).
4. The extension handoff file left behind when VS Code is not started for days: it stays 0600, is consumed once, and a second `setup` overwrites rather than appends (Task 14 test).
5. A gateway whose `/v1/models?flavors=all` is unsupported (older gateway, 200 without the new keys): gateway-connect and the extension fall back to `chat_completions` for every openai-listed row and say so once (Task 6 and Task 10 tests).

---

## Phase 1 — Spikes (throwaway; results recorded before Phase 2)

These run with the owner. Installing the Copilot CLI (`npm i -g @github/copilot`) and the Copilot app needs the owner's OK first. Record results in `docs/superpowers/spikes/2026-12-14-copilot-clients-spikes.md` (branch-local) and, if a result contradicts the spec, update the spec's affected section and note it in the ledger before Phase 2.

### Task 1: Spike — Copilot CLI and Copilot app

**Files:** Create `docs/superpowers/spikes/2026-12-14-copilot-clients-spikes.md`; throwaway stub under `/tmp/cpspike/` (never committed).

- [ ] **Step 1:** Ask the owner to OK installing the Copilot CLI; install it.
- [ ] **Step 2:** With an isolated `COPILOT_HOME`, find whether a persistent offline setting exists (`copilot help config`, `settings.json` keys, docs). Record yes/no and the exact key.
- [ ] **Step 3:** Run a loopback stub (records requests, answers a streamed text reply and one tool call) and point three providers at it: `type: anthropic`, `type: openai` + `wireApi: responses`, `type: openai` + `wireApi: completions`. Run `copilot -p "<prompt using a tool>"` offline per provider. Record, per provider: the exact request path appended to `baseUrl`, headers, auth header, body shape (save each body as `gateway/backend/internal/gateway/testdata/copilot_cli/<wire>_request.json` with the token replaced by `REDACTED`), and whether the tool round-trip completed.
- [ ] **Step 4:** If the owner has the Copilot app installed (ask), check whether a provider in `~/.copilot/providers.json` shows up in the app, and where the app writes its own provider config (file watch while adding one in Settings → Model providers). Record.
- [ ] **Step 5:** Commit the spike notes and the three request fixtures: `git commit -m "docs: record Copilot CLI spike results"`.

### Task 2: Spike — VS Code

**Files:** throwaway extension under `/tmp/cpspike/vscode-lm/` (never committed); append to the spike notes.

- [ ] **Step 1:** Build a minimal extension that registers vendor `op-ai-gateway-spike` with one model that echoes a fixed streamed reply and one tool call; the owner loads it (Extension Development Host or `--install-extension` of a packaged VSIX).
- [ ] **Step 2:** Owner checks and you record: the model appears in the picker; works in the Local harness; works in the Copilot harness (Agent Host) with and without `chat.agentHost.byokModels.enabled`; with VS Code signed out of Copilot, what `vscode.lm.selectChatModels({vendor: 'copilot'})` returns (log it).
- [ ] **Step 3:** Owner checks and you record: a Custom Endpoint group in `chatLanguageModels.json` with a plain-text `apiKey` (pointed at the stub) is accepted without a prompt; the exact file path and top-level shape VS Code writes for it.
- [ ] **Step 4:** Commit the spike notes: `git commit -m "docs: record VS Code spike results"`. If Step 2 shows extension models fail in the Copilot harness, rule in the ledger (Local harness only, warn in `status`) and continue.

## Phase 2 — Gateway

### Task 3: Native wire on the model listing (portal)

**Files:**
- Modify: `gateway/backend/internal/routing/vendor_copilot.go` (export `copilotChatWire` as `CopilotChatWire`, update callers)
- Create: `gateway/backend/internal/portal/model_native_api.go`
- Modify: `gateway/backend/internal/portal/service.go` (`ModelDTO` near :1654; `modelsResponse` assembly near :3752)
- Test: `gateway/backend/internal/portal/model_native_api_test.go`

**Interfaces:**
- Produces: `portal.ModelDTO.NativeAPI string` (`json:"native_api,omitempty"`), values from Global Constraints; `const portal.WireMessages = "messages"`, `WireResponses = "responses"`, `WireChatCompletions = "chat_completions"`; `func applicationNativeAPI(app routing.Application) string`; `func vendorNativeAPI(acc routing.VendorAccount, m routing.VendorAccountModel) string`; `func foldNativeAPI(wires []string) string` (all equal and non-empty → that, else "").

- [ ] **Step 1: Write failing tests** `TestApplicationNativeAPI` (table: messages passthrough → `messages`; responses passthrough only → `responses`; both passthrough → `messages`; translate/disabled/auto → `chat_completions`), `TestVendorNativeAPI` (anthropic key, anthropic subscription → `messages`; openai key, openai subscription → `responses`; gemini → `chat_completions`; Copilot row with Endpoints `["/chat/completions","/v1/messages"]` → `messages`, `["/responses"]` → `responses`), `TestFoldNativeAPI` (`[messages,messages]`→`messages`, `[messages,chat_completions]`→`""`, `[]`→`""`), and `TestModelsNativeAPIForGroupsAndAliases` through `Service.Models` using the existing portal test fixtures: group of two members on different wires → `""`; group of two `messages` members → `messages`; override alias → target's value; generated Claude alias row → target's value; name shared by a local app (chat) and a vendor Anthropic model → `""`.
- [ ] **Step 2:** Run `go test ./internal/portal/ -run 'NativeAPI' -count=1` (from `gateway/backend`). Expected: FAIL (undefined).
- [ ] **Step 3:** Implement the three functions and fold the per-name backend wires in `modelsResponse` next to where `flavors`/`isGroup`/aliases are folded (collect a `map[string][]string` of backend wires per name from mapping views and the vendor overlay; groups union their members'; aliases inherit via the existing `inheritTargetRow` path). Set `dto.NativeAPI = foldNativeAPI(...)`.
- [ ] **Step 4:** Run the Step 2 command, then `go test ./internal/portal/ ./internal/routing/ -count=1`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(models): compute each listed model's native wire`.

### Task 4: `/v1/models` metadata and the full listing

**Files:**
- Modify: `gateway/backend/internal/gateway/server.go` (`handleOpenAIModels` :2083 and helpers near :2221)
- Test: `gateway/backend/internal/gateway/copilot_models_listing_test.go`
- Modify: `docs/architecture/reference/api-surface.md` (:76), `docs/architecture/reference/openapi.yaml` (:1376, :1400)

**Interfaces:**
- Consumes: `ModelDTO.NativeAPI` (Task 3).
- Produces (each item, additive): `native_api` (omitted when empty), `api` (array: `chat_completions` if the row has the openai flavor, `messages` if it has the anthropic flavor, `responses` if `native_api == "responses"`; ordered native first), `kind` (`func modelKind(m portal.ModelDTO) string`: `embedding` if Embedding, `rerank` if Rerank, `transcription` if Transcription, `speech` if Speech, `image` if Image, `decision` if Decision, else `chat`), `capabilities.reasoning` (`m.Reasoning != nil`). Query `?flavors=all` on `/v1/models` and `/openai/v1/models`: rows with the openai OR anthropic flavor, generated Claude alias rows excluded; without the parameter the row set is unchanged.

- [ ] **Step 1: Write failing tests:** `TestModelsListingAddsWireAndKind` (an anthropic-native vendor row listed with openai flavor has `native_api:"messages"`, `api:["messages","chat_completions"]`, `kind:"chat"`; an embedding row has `kind:"embedding"`; a row without native wire has no `native_api` key), `TestModelsListingDefaultRowSetUnchanged` (anthropic-only row absent, alias row present, exactly as today), `TestModelsListingAllFlavors` (`?flavors=all`: anthropic-only row present with `api:["messages"]`; alias row absent; unknown value `?flavors=x` → same as no parameter).
- [ ] **Step 2:** Run `go test ./internal/gateway/ -run 'ModelsListing' -count=1`. Expected: FAIL.
- [ ] **Step 3:** Implement in `handleOpenAIModels`; keep `openAIModelDTOs` for the default path; add `allChatFlavorDTOs(models []portal.ModelDTO) []portal.ModelDTO`.
- [ ] **Step 4:** Run Step 2, then the existing listing tests: `go test ./internal/gateway/ -run 'Models|Alias|Reasoning|Flavor' -count=1`. Expected: PASS.
- [ ] **Step 5:** Document the keys and the parameter in `api-surface.md` and `openapi.yaml`; run `./scripts/check-docs.sh`. Expected: exit 0.
- [ ] **Step 6:** Commit: `feat(models): publish wire, kind and a full listing on /v1/models`.

### Task 5: Gateway conformance with Copilot CLI request shapes

**Files:**
- Test: `gateway/backend/internal/gateway/copilot_cli_conformance_test.go`
- Uses: `gateway/backend/internal/gateway/testdata/copilot_cli/*_request.json` (Task 1)

- [ ] **Step 1: Write the test** `TestCopilotCLIRequestShapes` — table over the three fixtures; each is sent (token replaced with a test token) to the gateway's own path for its wire (paths recorded in Task 1), against a mock upstream on the matching native wire; assert 200, a streamed response, and that the tool definition and the tool result reach the upstream unchanged.
- [ ] **Step 2:** Run `go test ./internal/gateway/ -run TestCopilotCLIRequestShapes -count=1`. If it passes, commit. If it fails, fix the gateway (smallest change, with its own test) and record the cause in the ledger.
- [ ] **Step 3:** Commit: `test(gateway): pin the Copilot CLI request shapes`.

## Phase 3 — `gateway-connect` `copilot-cli`

### Task 6: Shared Copilot catalog and the `copilot-cli` target (setup, update, status)

**Files:**
- Create: `gateway-connect/internal/copilotcat/catalog.go`, `catalog_test.go`
- Create: `gateway-connect/internal/target/copilotcli/{copilotcli.go,providers.go,switch.go,copilotcli_test.go}`
- Modify: `gateway-connect/main.go` (register `copilotcli.New()`)

**Interfaces:**
- Produces: `copilotcat.Model{ID, Name string; Wire string; ContextLength int; Vision, Reasoning bool}`; `copilotcat.Fetch(ctx context.Context, c *gatewayapi.Client, root string) (models []Model, warnings []string, err error)` — GETs `root+"/v1/models?flavors=all"`, keeps `kind == "chat"` (rows without `kind` are kept), skips rows with `original_model_id`, Wire = `native_api`, else first of `api`, else `chat_completions` with one warning "Gateway liefert keine Protokollangaben …" for the whole fetch.
- Target ID `copilot-cli`, title `GitHub Copilot CLI`; flags `copilot-home` (default `$COPILOT_HOME` or `~/.copilot`), `providers-file` (default `$COPILOT_PROVIDERS_CONFIG` or `<copilot-home>/providers.json`), `backup-dir`, `offline` (Task 7). Provider names exactly `op-ai-gateway-messages`, `op-ai-gateway-responses`, `op-ai-gateway-chat` (only those with at least one model are written); `baseUrl` per wire as recorded in Task 1; `bearerToken` = token. Models `id` = the gateway id exactly as listed (incl. `gh/…`), `provider` = the provider for its wire, `capabilities.supports.{toolCalls:true, streaming:true, vision, reasoning_effort: Reasoning}`, `maxContextWindowTokens` = ContextLength when > 0.

- [ ] **Step 1: Write failing tests:** `TestFetchKeepsChatRowsAndPicksWire` (httptest gateway: chat/embedding/alias rows; wire from `native_api`, from `api`, fallback with exactly one warning), `TestSetupWritesProvidersPerWire` (file mode 0600; three providers only when three wires present; other top-level keys and a user's own provider preserved), `TestUpdateReadsTokenBackAndRefreshesModels` (token taken from the written provider, models replaced, user's provider untouched), `TestStatusReportsInstalledConfiguredActive`, `TestDryRunWritesNothing`.
- [ ] **Step 2:** Run `go test ./internal/copilotcat/ ./internal/target/copilotcli/ -count=1` (from `gateway-connect`). Expected: FAIL.
- [ ] **Step 3:** Implement; reuse `fsx.Apply`, `jsonobj`, `targetutil`, `gatewayapi`. `Installed` = `copilot` on PATH or the home dir exists.
- [ ] **Step 4:** Run Step 2. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(connect): add the copilot-cli target`.

### Task 7: `copilot-cli` gateway-only and `on`/`off`

**Files:** Modify `gateway-connect/internal/target/copilotcli/{switch.go,offline.go}`, tests in `copilotcli_test.go`.

**Interfaces:** flag `offline` with values `setting` (only if Task 1 found a persistent key), `wrapper`, `warn`; interactive `setup` asks when the flag is absent and only `wrapper`/`warn` exist ("Copilot CLI nur über das Gateway erzwingen? [w]rapper / nur [W]arnung"). Wrapper path: `<copilot-home>/bin/copilot` (0755) that sets `COPILOT_OFFLINE=true` and execs the real binary by absolute path resolved at setup; `setup` prints the one PATH line the user must add and `status` warns while `<copilot-home>/bin` is not ahead of the real binary on PATH. Windows: `copilot.cmd` equivalent. Switch-state file `<copilot-home>/gateway-switch-state.json` holding the managed keys (the three providers, their models, the offline key or wrapper presence).

- [ ] **Step 1: Write failing tests:** `TestOffSwitchRemovesOnlyGatewayEntries` (user provider and user-added model survive; wrapper removed), `TestOnRestoresGatewayEntriesWithoutToken`, `TestWrapperExecsRealBinaryOffline` (runs the generated wrapper against a fake `copilot` that prints its env; asserts `COPILOT_OFFLINE=true`), `TestStatusWarnsOnGitHubTokenEnv` (each of `GH_TOKEN`, `GITHUB_TOKEN`, `COPILOT_GITHUB_TOKEN` set → a warning naming it, token value never printed), `TestWarnModeStatusWarnsWhileOfflineUnset`.
- [ ] **Step 2:** Run `go test ./internal/target/copilotcli/ -count=1`. Expected: FAIL.
- [ ] **Step 3:** Implement following `claudecode/switch.go` (`Capture`/`Restore` per managed key).
- [ ] **Step 4:** Run Step 2, then `GOOS=windows go vet ./... && GOOS=darwin go vet ./...`. Expected: PASS / no output.
- [ ] **Step 5:** Commit: `feat(connect): keep the Copilot CLI on the gateway`.

## Phase 4 — `gateway-connect` `vscode`, BYOK mode

### Task 8: VS Code locator and JSONC editing

**Files:**
- Create: `gateway-connect/internal/vscodecfg/{locate.go,jsonc.go,locate_test.go,jsonc_test.go}`
- Modify: `gateway-connect/go.mod` (add `github.com/tailscale/hujson`, BSD-3-Clause — ruling: comment-preserving edits need a JSONC library; record in the licensing doc if it lists dependencies)

**Interfaces:**
- Produces: `vscodecfg.Install{Flavor string /* "stable"|"insiders" */; UserDir string; CLI string}`; `vscodecfg.Locate(env target.Env, userDirFlag, flavorFlag string) (Install, error)` — user dir: darwin `~/Library/Application Support/Code[ - Insiders]/User`, linux `~/.config/Code[ - Insiders]/User`, windows `%APPDATA%\Code[ - Insiders]\User`; CLI: `code`/`code-insiders` on PATH, else darwin `/Applications/Visual Studio Code[ - Insiders].app/Contents/Resources/app/bin/code`. `vscodecfg.SetKeys(src []byte, set map[string]any, remove []string) ([]byte, error)` and `vscodecfg.GetKey(src []byte, key string) (json.RawMessage, bool, error)` — top-level keys only, comments and formatting outside the touched keys preserved.

- [ ] **Step 1: Write failing tests:** `TestLocatePerOS` (table over GOOS × flavor), `TestSetKeysPreservesCommentsAndTrailingCommas` (input with line and block comments, trailing comma, unrelated keys → only the touched keys differ; byte-compare the untouched lines), `TestSetKeysOnEmptyOrMissingFile`, `TestRemoveKeys`.
- [ ] **Step 2:** Run `go test ./internal/vscodecfg/ -count=1`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run Step 2. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(connect): locate VS Code and edit its JSONC settings`.

### Task 9: `vscode` target, BYOK mode

**Files:** Create `gateway-connect/internal/target/vscode/{vscode.go,byok.go,settings.go,switch.go,vscode_test.go}`; modify `gateway-connect/main.go`.

**Interfaces:**
- Consumes: `copilotcat.Fetch`, `vscodecfg.*`.
- Target ID `vscode`, title `VS Code (GitHub Copilot Chat)`; flags `mode` (`byok`|`extension`; interactive `setup` asks "VS Code anbinden über [B]YOK oder die [E]xtension?"), `user-dir`, `flavor`, `backup-dir`. Mode is stored in the switch-state file `<UserDir>/op-ai-gateway/gateway-switch-state.json`.
- BYOK group in `chatLanguageModels.json` (shape as recorded in Task 2): name `OP AI Gateway`; per model `id`, `name`, `url` (wire → gateway path, as Task 2/5 recorded), `apiType` (`messages`|`responses`|`chat-completions`), `toolCalling: true`, `vision`, `maxInputTokens` = ContextLength when > 0, `statefulResponses: false` on `responses`, no `apiKey` written; an existing `apiKey` value in the group is preserved on every rewrite.
- Managed `settings.json` keys: `chat.agentHost.byokModels.enabled: true`; `chat.byokUtilityModelDefault: "mainAgent"`; `chat.utilityModel`, `chat.utilitySmallModel` = `<vendor>/<id>` (`customendpoint/<id>` in BYOK mode, `op-ai-gateway/<id>` in Extension mode) of the first listed chat model whose id contains `mini`, `haiku` or `flash` (else the first chat model).

- [ ] **Step 1: Write failing tests:** `TestByokSetupWritesGroupAndSettings` (0600 file; group exact shape; managed keys set; other settings and comments intact), `TestByokUpdatePromptsForTokenAndPreservesApiKeyRef` (`NeedsCredentials(update, byok) == true`; group `apiKey` value `${input:chat.lm.secret.abc}` survives the rewrite; token not written anywhere), `TestOffRemovesGroupAndRevertsManagedKeysOnly` (a setting the user changed after setup survives), `TestOnRestores`, `TestSetupPrintsSignOutStep` (German instructions: sign out of GitHub Copilot via the Accounts menu; enter the token once under „Chat: Sprachmodelle verwalten“ → OP AI Gateway → API-Schlüssel), `TestStatusModeByok`.
- [ ] **Step 2:** Run `go test ./internal/target/vscode/ -count=1`. Expected: FAIL.
- [ ] **Step 3:** Implement; `mode=extension` returns a "noch nicht verfügbar" user error until Task 14.
- [ ] **Step 4:** Run Step 2. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(connect): add the vscode target in BYOK mode`.

## Phase 5 — VS Code extension

### Task 10: Extension scaffold, sign-in and CI

**Files:**
- Create: `vscode-extension/{package.json,tsconfig.json,eslint.config.js,.prettierrc,.vscodeignore,README.md,src/extension.ts,src/auth.ts,src/gatewayClient.ts,src/status.ts,test/auth.test.ts}`
- Modify: `.github/workflows/ci.yml` (new job `vscode-extension`: node 26, `working-directory: vscode-extension`, `npm ci`, `npm run format:check`, `npm run lint`, `npm run build`, `npm test`, `npm run package`)
- Create: `scripts/check-extension-version.sh` + run it in that job (fails when `package.json` version ≠ `gateway-connect/internal/version/version.go` `Version`)

**Interfaces:**
- `package.json`: identity from Global Constraints; `engines.vscode` = the minimum version supporting `registerLanguageModelChatProvider` (check the API docs; ≥ 1.104); `contributes.languageModelChatProviders: [{vendor: "op-ai-gateway", displayName: "OP AI Gateway"}]`; commands `opAiGateway.signIn` ("OP AI Gateway: Sign in"), `opAiGateway.signOut`, `opAiGateway.refreshModels`; activation on startup finished. Unit tests run with `vitest` (pure modules; `vscode` mocked).
- `auth.ts`: `const HANDOFF_FILE = "handoff.json"` in `context.globalStorageUri`; `consumeHandoff(storageDir: string, secrets: SecretStore): Promise<Credentials | undefined>` — reads `{gateway_url, token}`, stores token under secret key `opAiGateway.token` and URL in globalState `opAiGateway.url`, deletes the file, refuses a file not owned by the user or with group/other bits set (non-Windows); `Credentials{url: string; token: string}`.
- `gatewayClient.ts`: `class GatewayClient { constructor(creds: Credentials, fetchImpl?: typeof fetch); listModels(): Promise<GatewayModel[]> }` — `GET <url>/v1/models?flavors=all`, Bearer header; `GatewayModel{id, name, wire: Wire, contextLength?: number, vision: boolean, reasoning: boolean}` with the same keep/skip/fallback rules as `copilotcat.Fetch`; `type Wire = "messages" | "responses" | "chat_completions"`.

- [ ] **Step 1: Write failing tests** `test/auth.test.ts`: handoff consumed once and deleted; mode 0644 file refused; missing file → undefined. `test/gatewayClient.test.ts`: wire selection and fallback, alias/non-chat rows skipped, token only in the Authorization header.
- [ ] **Step 2:** `cd vscode-extension && npm install && npm test`. Expected: FAIL.
- [ ] **Step 3:** Implement; status bar shows `OP AI Gateway` with signed-in/out and reachability.
- [ ] **Step 4:** `npm run format:check && npm run lint && npm run build && npm test && npm run package && sh ../scripts/check-extension-version.sh`. Expected: all pass, `op-ai-gateway-<version>.vsix` produced.
- [ ] **Step 5:** Commit: `feat(vscode): scaffold the OP AI Gateway extension`.

### Task 11: Wire adapters

**Files:** Create `vscode-extension/src/wires/{common.ts,messages.ts,responses.ts,chatCompletions.ts}` and `test/wires/*.test.ts` with SSE fixtures in `test/fixtures/`.

**Interfaces:**
- `common.ts`: neutral types `ChatTurn{role: "user"|"assistant"; parts: Part[]}`, `Part = {kind:"text"; text} | {kind:"image"; mime; data: Uint8Array} | {kind:"toolCall"; id; name; input: object} | {kind:"toolResult"; callId; content: string} | {kind:"thinking"; text; signature?: string}`, `ToolDef{name; description; inputSchema: object}`, `OutEvent = {kind:"text"; text} | {kind:"toolCall"; id; name; input: object} | {kind:"thinking"; text; signature?: string}`.
- Each wire module: `buildRequest(model: GatewayModel, turns: ChatTurn[], tools: ToolDef[], opts: {maxTokens?: number; system?: string}): {path: string; body: object}` and `parseStream(lines: AsyncIterable<string>, signal: AbortSignal): AsyncIterable<OutEvent>`. Paths: `/v1/messages`, `/v1/responses` (`store: false`, no `previous_response_id`), `/v1/chat/completions` (`stream: true`). Messages keeps thinking blocks with signatures across turns; images only when `model.vision`.

- [ ] **Step 1: Write failing tests** per wire: text-only request body (snapshot), tool definitions and a tool-call/tool-result round trip, image part dropped when `vision` false, streamed text deltas assembled, a streamed tool call with argument deltas assembled into one `toolCall` event, a thinking block with signature emitted and re-sent on the next turn (messages), abort stops iteration without throwing.
- [ ] **Step 2:** `npm test -- wires`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** `npm test && npm run lint`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(vscode): speak Messages, Responses and chat completions`.

### Task 12: Language-model provider, guard and self-update

**Files:** Create `vscode-extension/src/{provider.ts,guard.ts,selfUpdate.ts}`, tests; modify `src/extension.ts`.

**Interfaces:**
- `provider.ts`: implements `vscode.LanguageModelChatProvider`: `provideLanguageModelChatInformation` from `GatewayClient.listModels()` (cached; refreshed on activation, on `opAiGateway.refreshModels`, every 15 minutes); `provideLanguageModelChatResponse` maps `LanguageModelChatMessage` parts to `ChatTurn` (Task 11), calls the wire adapter, reports `LanguageModelTextPart` / `LanguageModelToolCallPart` / thinking parts where the API has them, honours the cancellation token; `provideTokenCount` = `Math.ceil(chars / 4)` (ruling). Errors: 401 → prompt "OP AI Gateway: Sign in"; 429 → message with the gateway's error text.
- `guard.ts`: `checkDirectCopilot(lm: Pick<typeof vscode.lm, "selectChatModels">): Promise<boolean>` per Task 2's finding; when true, a persistent warning status-bar item and one notification per session ("GitHub Copilot ist direkt nutzbar – Anfragen laufen dann am Gateway vorbei. Melde VS Code bei GitHub Copilot ab.").
- `selfUpdate.ts`: `checkForUpdate(client, currentVersion): Promise<{version: string} | undefined>` reads `GET /api/connect/v1/download/vscode-extension.json` (Task 13); on a different version downloads `/api/connect/v1/download/vscode-extension` to a temp file, verifies `X-Checksum-SHA256`, installs via `workbench.extensions.installExtension`, offers "Neu laden". Daily and on activation.

- [ ] **Step 1: Write failing tests:** provider maps a mixed message (text + tool result + image) to the right wire per model; a model without native wire goes to chat completions; cancellation aborts the fetch; guard true/false paths; self-update skips equal version, rejects checksum mismatch, never logs the token.
- [ ] **Step 2:** `npm test`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** `npm run format:check && npm run lint && npm run build && npm test`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(vscode): offer gateway models in Copilot Chat`.

### Task 13: Build and serve the VSIX

**Files:**
- Modify: `gateway/deploy/Dockerfile.agent-builder` (stage `FROM node:26 AS vsix`: copy `vscode-extension/`, `npm ci`, `npm run package`; final stage copies the `.vsix` to `/vsix/`), `gateway/deploy/build-agents.sh` (when `BUILD_AGENTS`: copy to `$AGENT_OUT_DIR/vscode/op-ai-gateway.vsix`, write `$AGENT_OUT_DIR/vscode/manifest.json` `{schema:1, version, filename, size, sha256, built_at}` atomically, 0644), `gateway/deploy/build-agents.test.sh`
- Modify: `gateway/backend/internal/gateway/connect_binaries.go` (`serveConnectTarget`: targets `vscode-extension` → the VSIX with `X-Checksum-SHA256`, `Content-Type: application/octet-stream`, attachment name `op-ai-gateway-<version>.vsix`; `vscode-extension.json` → the manifest; 404 `connect.extension_unavailable` when absent)
- Test: `gateway/backend/internal/gateway/connect_binaries_test.go`

- [ ] **Step 1: Write failing tests:** `TestConnectDownloadServesExtension` (checksum header, body bytes), `TestConnectDownloadExtensionManifest`, `TestConnectDownloadExtensionUnavailable` (404 code), `TestConnectDownloadExtensionRequiresGatewayUseToken`; shell test case: `BUILD_AGENTS=true` with a fake VSIX → manifest fields and checksum.
- [ ] **Step 2:** `go test ./internal/gateway/ -run 'ConnectDownload' -count=1` and `sh gateway/deploy/build-agents.test.sh`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Rerun Step 2. Expected: PASS. Build the image once: `docker build -f gateway/deploy/Dockerfile.agent-builder .` (ask before starting Docker Desktop if it is not running).
- [ ] **Step 5:** Commit: `feat(connect): build and serve the VS Code extension`.

### Task 14: `vscode` target, Extension mode and mode switching

**Files:** Create `gateway-connect/internal/target/vscode/extension.go`; modify `vscode.go`, `switch.go`, tests.

**Interfaces:** Extension mode `setup`: download `<root>/api/connect/v1/download/vscode-extension` to a temp file, verify the checksum header, `<CLI> --install-extension <file> --force`; write the handoff file `<UserDir>/globalStorage/op-ai-gateway.op-ai-gateway/handoff.json` (0600, `{gateway_url, token}`, replaced not appended); remove a BYOK group gateway-connect wrote; set the managed settings keys as in BYOK. `update` in Extension mode is a no-op with a German message that the extension updates itself. `--mode` on `setup` when the other mode is active switches modes (removes the other's entries). Ruling: the `code` CLI cannot disable an extension, so `off` uninstalls (`--uninstall-extension op-ai-gateway.op-ai-gateway`) and `on` reinstalls from the gateway, which needs credentials: `NeedsCredentials(ActionOn, mode=extension) = true`.

- [ ] **Step 1: Write failing tests** (fake `code` binary in `testdata/fakecode/main.go` recording its args, httptest gateway): `TestExtensionSetupInstallsAndWritesHandoff` (0600, content, checksum verified), `TestExtensionSetupRejectsChecksumMismatch`, `TestSecondSetupReplacesHandoff`, `TestSwitchByokToExtensionRemovesGroup`, `TestSwitchExtensionToByokUninstalls`, `TestOffUninstallsAndRevertsKeys`, `TestTokenNeverInArgs` (fake `code` args contain no token).
- [ ] **Step 2:** `go test ./internal/target/vscode/ -count=1`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Rerun Step 2, then the gateway-connect CI set: `golangci-lint fmt --diff && golangci-lint run && go test ./... && GOOS=windows go vet ./... && GOOS=darwin go vet ./...`. Expected: clean.
- [ ] **Step 5:** Commit: `feat(connect): install the VS Code extension and switch modes`.

## Phase 6 — `copilot-app`

### Task 15: `copilot-app` target

**Files:** Create `gateway-connect/internal/target/copilotapp/{copilotapp.go,copilotapp_test.go}`; modify `main.go`.

**Interfaces:** ID `copilot-app`, title `GitHub Copilot App`. If Task 1 found the app reads `providers.json`: `setup` writes it through the `copilot-cli` provider writer (export it from `copilotcli` as `WriteProviders(...)`) and prints that the key must be entered once in the app. Otherwise `setup` verifies the token against `/v1/models` and prints, per wire, provider type, base URL and model ids to enter in Settings → Model providers. Both print: "Die Copilot App verlangt eine GitHub-Anmeldung; GitHub-Modelle bleiben dort auswählbar." `status` = `manual` detail in the print case. `on`/`off`/`update` supported only in the file case.

- [ ] **Step 1: Write failing tests** for the branch Task 1 selected: printed values exact (base URLs, model ids), token never printed, the GitHub-sign-in notice present; file case: providers written as in Task 6.
- [ ] **Step 2:** `go test ./internal/target/copilotapp/ -count=1`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Rerun Step 2. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(connect): add the copilot-app target`.

## Phase 7 — Documentation

### Task 16: Architecture docs and README

**Files:** Modify `docs/architecture/09-architecture-decisions.md` (new **ADR-147** "GitHub Copilot clients through the gateway": the three clients, BYOK vs. extension, native wire per model, gateway-only limits per client, token storage per client; check the highest ADR on `origin/main` before numbering), `05-building-block-view.md` §5.5 (new targets, `copilotcat`, `vscodecfg`; the extension as a building block), `07-deployment-view.md` §7.7 (VSIX in the agent builder and the `agent-bin` volume), `reference/api-surface.md` (the two download targets), `reference/openapi.yaml` (same), `12-glossary.md` (BYOK, LM chat provider), `gateway-connect/README.md` (German: the three targets, modes, gateway-only behaviour per client, sign-out step).

- [ ] **Step 1:** Write the docs.
- [ ] **Step 2:** Run `./scripts/check-docs.sh`. Expected: exit 0.
- [ ] **Step 3:** Commit: `docs: describe the GitHub Copilot client integrations`.
