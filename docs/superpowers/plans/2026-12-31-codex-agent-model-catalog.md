# Codex Agent Model Catalog Implementation Plan (#586)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A Codex agent from `images/agent-codex` offers the gateway's models, with image generation and web
search as the gateway grants them, and the portal lets the user pick the session's model at start.

**Architecture:** A new non-interactive Go program in the gateway-connect module (`op-codex-setup`) runs
in the image before every `codex-acp` start. It reuses gateway-connect's catalog and features code and
writes `model_catalog_json` and the `custom-gateway` provider keys into `$CODEX_HOME/config.toml`. The
gateway gets a template switch for plain HTTP, a server-side "agent models for a token" list, a start
model on the run settings, and a hub rule that applies it (or skips an unreachable `default_model`).

**Tech Stack:** Go 1.26 (gateway-connect, gateway backend), POSIX sh (entrypoint), Docker multi-stage,
React/TypeScript/Vite (portal), Python 3 (CI live check stub only).

**Spec:** `docs/superpowers/specs/2026-12-31-codex-agent-model-catalog-design.md`. Read it first. It holds
the spike evidence, the user's decisions and the reasons.

## Global Constraints

- Pins stay: codex-acp **2.16.1**, Codex **0.178.0** (via codex-acp's `@openai/codex` dependency),
  node `24.24.0-slim` by digest. The Go build stage uses a `golang:1.26` image **pinned by digest**.
- gateway-connect imports nothing from the gateway, and the gateway imports nothing from gateway-connect.
- Provider id written in `config.toml`: exactly `custom-gateway`. Actor header: `x-openai-actor-authorization`
  = `op-ai-gateway`. Flag: `supports_standalone_web_search = true`. Catalog file:
  `$CODEX_HOME/op-gateway-models.json`, mode `0600`.
- The run token is read from the `OP_RUN_TOKEN` env through the provider map's `env_key`. It never goes
  into argv, logs, stdout, or any file.
- The entrypoint's stdout carries only the existing `_op/startup` failure line. The program writes
  nothing to stdout.
- The catalog step never fails a start. Budget: **20 s** total.
- HTTP rule: an `https` URL is never downgraded. `http` is allowed on a loopback host. Any other `http`
  needs `OP_CATALOG_ALLOW_HTTP=1`, which comes from the template field `catalog_allow_http` (default
  `false`).
- New error code: `400 agents.model_not_allowed`. Existing codes are unchanged.
- The agent model list = `Portal.Models(parent)` rows whose `Flavors` contain `routing.APIFlavorOpenAI`,
  minus `routing.OpenAISubscriptionImageModel` (`gpt-image-2`).
- Portal strings in German and English together (`i18n.ts`). Run `npm run format:check` before pushing.
- Every Go module: `golangci-lint fmt --diff` and `golangci-lint run` (gofumpt, gocritic). Run the
  backend with the build tags `e2e_agent,e2e_area` too.
- Store changes: verify with `OP_AI_GATEWAY_TEST_POSTGRES_DSN` set (the Postgres leg).
- Commits carry no Claude attribution or co-author trailer. Commit bodies are substantive, because the
  squash merge takes its description from them.
- The migration number is the next free one on `origin/main` **at implementation time** (169 is the
  highest today). Re-check before committing, because parallel branches collide.

## Review Focus

1. **Gateway down at start or slow `/v1/models`.** The agent still starts within the 20 s budget, with
   the previous catalog or Codex's bundled one, and stderr says why. Task 2 tests a hanging server.
2. **A state area brings back an old `config.toml` and catalog, then the fetch fails.** The last good
   catalog stays in use, and `config.toml` still points at an existing file. Task 2 tests this.
3. **A token loses image access between sessions.** The next start removes the actor header, so no stale
   header is left. Task 2 tests a header set before and image false now.
4. **A stale portal form sends a model the token no longer reaches.** The backend answers
   `agents.model_not_allowed` before any container starts. Task 6 tests this.
5. **A template `default_model` that the catalog hides** (any bundled model the gateway does not serve).
   The session still starts and logs the skip. Task 6 tests the hub rule with a model missing from the
   options.

---

### Task 1: English catalog texts in gateway-connect

**Files:**
- Modify: `gateway-connect/internal/target/codex/catalog.go` (`reasoningLevels`, `capabilityLabels`,
  `capabilityDetails`, `mergeModel` description, `localContext` texts and warning, `BuildCatalog`)
- Test: `gateway-connect/internal/target/codex/catalog_test.go`

**Interfaces:**
- Produces: `type CatalogTexts struct` holding every user-facing string `BuildCatalog` writes:
  - the model-id prefix;
  - the local-model description with context and without context (`fmt` formats taking provider name and
    token count);
  - the missing-context warning;
  - the capabilities prefix, yes and no, the four capability labels;
  - the seven reasoning-level descriptions.
- Produces: `var GermanCatalogTexts, EnglishCatalogTexts CatalogTexts`.
- Produces: `func BuildCatalogWithTexts(rows []gatewayapi.Row, bundled, existing *jsonobj.Object, providerName string, texts CatalogTexts) (*jsonobj.Object, []string, error)`.
  `BuildCatalog` keeps its signature and calls it with `GermanCatalogTexts`.

- [ ] **Step 1: Write the failing test.** Add `TestBuildCatalogWithEnglishTexts`. With one local row
  (with `context_length`) and one without, plus a bundled fixture from the existing tests, assert three
  things: the descriptions start with `"Model ID: <slug>"`; they contain
  `"Local model via op-ai-gateway. Context: 32768 tokens (/v1/models)."`; and the warning reads
  `"<slug>: context_length missing; using 32768 tokens."`. Assert that a reasoning level's description is
  the English one (`"Medium reasoning effort"` for `medium`).
- [ ] **Step 2: Run it.** `cd gateway-connect && go test ./internal/target/codex/ -run TestBuildCatalogWithEnglishTexts` fails: `BuildCatalogWithTexts` is undefined.
- [ ] **Step 3: Implement.** Thread `texts` through `catalogMerge` instead of the package-level
  literals. The German values are the current literals, byte for byte.
- [ ] **Step 4: Run all codex tests.** `go test ./internal/target/codex/` passes. Every existing German
  assertion is unchanged.
- [ ] **Step 5: Commit** `refactor(connect): make the Codex catalog texts a parameter`.

### Task 2: The `op-codex-setup` program

**Files:**
- Modify: `gateway-connect/internal/target/codex/catalog.go` (`providerURL`), `features.go`
- Create: `gateway-connect/internal/agentsetup/agentsetup.go`, `agentsetup_test.go`
- Create: `gateway-connect/cmd/op-codex-setup/main.go`
- Test: reuse `gateway-connect/internal/target/codex/testdata/fakecodex` (extend it only if
  `config/batchWrite` or `debug models` coverage is missing)

**Interfaces:**
- Consumes: `BuildCatalogWithTexts`, `EnglishCatalogTexts` (Task 1); `BundledCatalog`, `ValidateCatalog`,
  `AppServerRequest`.
- Produces (codex package):
  - `type FetchOptions struct { Timeout time.Duration; AllowPlainHTTP bool }`;
  - `func FetchModelsWith(ctx, provider map[string]any, o FetchOptions) ([]gatewayapi.Row, error)`;
  - `func FetchFeaturesWith(ctx, provider map[string]any, o FetchOptions) (Features, error)`.

  `FetchModels` and `FetchFeatures` keep their behaviour (`AllowPlainHTTP=false`). With `AllowPlainHTTP`,
  `providerURL` accepts any `http` host. `https` handling is unchanged.
- Produces (agentsetup):
  - `type Config struct { GatewayURL, CodexHome, CodexBinary string; AllowHTTP bool; Budget time.Duration; Stderr io.Writer }`;
  - `func Run(ctx context.Context, c Config) (Summary, error)`;
  - `type Summary struct { Models int; ImageGeneration, WebSearch bool }`;
  - `func ConfigFromEnv(getenv func(string) string) (Config, error)`:
    - `OP_GATEWAY_URL` is required;
    - `CODEX_HOME` defaults to `$HOME/.codex`;
    - `CODEX_PATH` is used, else the first existing path matching
      `/usr/local/lib/node_modules/@agentclientprotocol/codex-acp/node_modules/@openai/codex-linux-*/vendor/*/bin/codex`;
    - `OP_CATALOG_ALLOW_HTTP == "1"`;
    - `Budget` = 20 s.
- The provider map Run builds: `{"base_url": GatewayURL + "/v1", "env_key": "OP_RUN_TOKEN"}`.
- `config.toml` edits, made through `AppServerRequest(..., "config/read", {"includeLayers": true})` and
  then `"config/batchWrite"` with `expectedVersion` (the pattern of gateway-connect's
  `stage.writeConfig`), `mergeStrategy: "replace"`:
  - `model_catalog_json` = absolute path of `op-gateway-models.json`;
  - `model_providers.custom-gateway` = a table holding only
    `http_headers = { "x-openai-actor-authorization" = "op-ai-gateway" }` when image is on and
    `supports_standalone_web_search = true` when search is on (an empty table when both are off).

  Nothing else is written.
- Order: fetch models and features → bundled → previous catalog (read
  `$CODEX_HOME/op-gateway-models.json` if present) → `BuildCatalogWithTexts(..., "op-ai-gateway",
  EnglishCatalogTexts)` → `ValidateCatalog` in a temp `CODEX_HOME` → atomic write of the catalog (temp
  file + rename, `0600`) → `config.toml` edits.
- A features error: the catalog is still installed, the provider table is left as it was, and Run
  returns an error that says so. A models error or an empty model list: nothing is written.

- [ ] **Step 1: Write the failing tests** in `agentsetup_test.go` (an `httptest` gateway and the fake
  codex):
  - `TestRunInstallsCatalogAndFeatures`: models `[local-qwen]`, features `{image:true, search:true}`.
    The catalog file exists with mode `0600` and lists `local-qwen`. `config.toml` has
    `model_catalog_json` and both provider keys. The `Summary` is `{1,true,true}`.
  - `TestRunFeatureCombinations`: four sub-tests for image × search. Each starts from a `config.toml`
    holding both keys and asserts exactly the expected keys afterwards. This covers Review Focus 3.
  - `TestRunFetchFailureKeepsFiles`: a previous catalog and `config.toml`, then the gateway answers
    `500`. Both files are byte-identical afterwards, and Run returns an error. This covers Review Focus 2.
  - `TestRunHonoursBudget`: the gateway never answers. Run returns within `Budget + 2s`. This covers
    Review Focus 1.
  - `TestRunHTTPRule`: `https://` → requests over TLS (`httptest.NewTLSServer`, client trusts it);
    `http://127.0.0.1` → allowed; `http://gw.example` without `AllowHTTP` → error naming
    `catalog_allow_http`, and no request sent; with `AllowHTTP` → allowed (a custom dialer to the test
    server).
  - `TestRunNeverLeaksToken`: the stderr buffer and the catalog never contain the `OP_RUN_TOKEN` value.
- [ ] **Step 2: Run them.** `cd gateway-connect && go test ./internal/agentsetup/` fails: the package is
  missing.
- [ ] **Step 3: Implement** `FetchOptions`, then `agentsetup.Run` and `ConfigFromEnv`, then `main.go`.
  `main` calls `ConfigFromEnv(os.Getenv)` and `Run`. On success it prints one stderr line,
  `op-codex-setup: <n> models, image generation on|off, web search on|off`. On failure it prints
  `op-codex-setup: warning: <reason>; the agent starts with its previous model list` and exits 1. It
  never writes to stdout.
- [ ] **Step 4: Run.** `go test ./...` and `golangci-lint fmt --diff ./... && golangci-lint run ./...`
  in `gateway-connect` pass.
- [ ] **Step 5: Commit** `feat(connect): op-codex-setup writes the Codex agent's catalog and features`.

### Task 3: The image runs `op-codex-setup`

**Files:**
- Modify: `images/agent-codex/Dockerfile`, `images/agent-codex/entrypoint.sh`,
  `images/agent-codex/entrypoint_test.sh`, `images/agent-codex/README.md`
- Create: `images/agent-codex/Dockerfile.dockerignore` (BuildKit's per-Dockerfile ignore file), keeping
  the context to `gateway-connect/` and `images/agent-codex/`
- Modify: `.github/workflows/ci.yml` (`agent-image` job: build with
  `docker build -f images/agent-codex/Dockerfile -t op-agent-codex:ci .`; the trigger filter also
  matches `^gateway-connect/`), `Makefile` (`test-agent-image-entrypoint` unchanged; add
  `build-agent-image`)

**Interfaces:**
- Consumes: the `op-codex-setup` binary (Task 2), installed at `/usr/local/bin/op-codex-setup`.
- Produces: an entrypoint function `agent_setup` that every `exec codex-acp` path calls first.
  - It runs only when `OP_GATEWAY_URL` and `OP_RUN_TOKEN` are non-empty.
  - It runs `op-codex-setup >&2`.
  - A non-zero exit logs `entrypoint: op-codex-setup failed (status N); starting anyway` to stderr and
    continues.

- [ ] **Step 1: Write the failing tests** in `entrypoint_test.sh`:
  - a stub `op-codex-setup` on `PATH` that records its calls;
  - each of the three start paths (kept repo, fresh clone or empty workspace, `OP_WORKSPACE_DIR`, shared
    worktree) calls it exactly once before `codex-acp`;
  - a stub that exits 1 still reaches `codex-acp`;
  - a stub that writes to stdout leaves the entrypoint's stdout empty;
  - with no `OP_RUN_TOKEN` it is not called.
- [ ] **Step 2: Run them.** `sh images/agent-codex/entrypoint_test.sh` fails on the new cases.
- [ ] **Step 3: Implement.** In the Dockerfile, add a `golang:1.26@sha256:<digest>` build stage
  (`CGO_ENABLED=0 go build -trimpath -o /out/op-codex-setup ./cmd/op-codex-setup`, with `gateway-connect/`
  as the working directory). Copy the binary in the final stage, and set
  `ENV CODEX_PATH=<the vendored codex path for TARGETARCH>`: map amd64 to `x86_64-unknown-linux-musl`
  and arm64 to `aarch64-unknown-linux-musl`. Resolve the digest the way the README describes for node,
  and record it in the README. In the entrypoint, add `agent_setup` and call it before every
  `exec codex-acp`.
- [ ] **Step 4: Run.** The entrypoint tests pass on the host. Then build the image and run the tests
  inside it, as the CI job does, and run the ACP `initialize` smoke check by hand: `docker build -f
  images/agent-codex/Dockerfile -t op-agent-codex:dev .`.
- [ ] **Step 5: Commit** `feat(agent-image): run op-codex-setup before codex-acp`. The README covers the
  new step, the build command, the golang pin, and the pin note: "on a codex-acp or Codex bump re-check
  that the provider is still named `custom-gateway` and that `config.toml` provider keys still merge".

### Task 4: CI live check of the image

**Files:**
- Create: `images/agent-codex/livecheck/stub.py`, `images/agent-codex/livecheck/drive.py`,
  `images/agent-codex/livecheck/run.sh`. Start from `/tmp/spike586/stub.py` and `drive.py`. Those were
  written for this, and the spec explains them. Copy their logic and give them the SPDX header.
- Modify: `.github/workflows/ci.yml` (a step in `agent-image` after the smoke check), `Makefile`
  (`test-agent-image-live`)

**Interfaces:**
- `run.sh <image>`:
  - starts the stub on a free port, serving `/v1/models` with `[local-qwen, gpt-6.3-astra]`,
    `/v1/codex/features` with `{image:true, search:true}`, and a minimal `/v1/responses` SSE;
  - runs `drive.py` against the image with `--add-host=host.docker.internal:host-gateway`,
    `OP_GATEWAY_URL=http://host.docker.internal:<port>` and `OP_CATALOG_ALLOW_HTTP=1`;
  - exits non-zero on any failed assertion.
- Assertions:
  - the `model` option's values are exactly `{local-qwen, gpt-6.3-astra}`;
  - after `session/set_config_option model=local-qwen`, the stub logs a `/v1/responses` request with
    `"model":"local-qwen"`;
  - that request's `additional_tools` text contains `image_gen` and `web.run`.

- [ ] **Step 1:** Write `run.sh`, `stub.py` and `drive.py`, with the assertions above.
- [ ] **Step 2:** Run `make test-agent-image-live` against the image from Task 3. It passes. Then
  temporarily set `OP_CATALOG_ALLOW_HTTP=0` in `run.sh`: the model assertion fails, which proves the
  check works. Revert.
- [ ] **Step 3:** Add the CI step, then commit `ci(agent-image): live check of the gateway catalog and
  features`. The commit body names what the check guards: the `custom-gateway` merge and the
  `model_catalog_json` read at app-server start.

### Task 5: Template switch `catalog_allow_http`

**Files:**
- Modify: `gateway/backend/internal/routing/agents.go` (`AgentTemplate.CatalogAllowHTTP bool`)
- Modify: `gateway/backend/internal/store/migrate.go` (new migration
  `agent_templates_catalog_allow_http`, adding `catalog_allow_http integer not null default 0` through
  `addColumnIfMissing`, the pattern of `migration166Up`)
- Modify: `gateway/backend/internal/store/sqlite_agents.go` (insert, update and scan; it serves every
  driver)
- Modify: `gateway/backend/internal/portal/service_agent_templates.go` (input and DTO
  `catalog_allow_http`)
- Modify: `gateway/backend/internal/portal/service_agent_sessions.go` (`AgentInstanceEnv`: set
  `EnvCatalogAllowHTTP = "OP_CATALOG_ALLOW_HTTP"` to `"1"` when the template's flag is on, otherwise
  leave it unset)
- Modify: `gateway/frontend/src/api/agents.ts`, `components/AgentTemplateEditor.tsx`, `i18n.ts`
- Test: the store's agent template tests, `portal/service_agent_sessions_test.go` (env), and the
  frontend `AgentTemplateEditor` tests

**Interfaces:**
- Produces: `routing.AgentTemplate.CatalogAllowHTTP`, the JSON field `catalog_allow_http`, and the env
  `OP_CATALOG_ALLOW_HTTP=1`.

- [ ] **Step 1: Write the failing tests.**
  - The store round-trip for `CatalogAllowHTTP=true`, on every driver.
  - `AgentInstanceEnv` sets `OP_CATALOG_ALLOW_HTTP=1` only when the flag is on.
  - A released vault entry cannot set `OP_CATALOG_ALLOW_HTTP`, because `OP_*` is reserved; check that
    the existing reserved-name rule already covers it.
  - The editor renders a checkbox (label key `agents.catalogAllowHttp`), defaults to off and sends
    `catalog_allow_http`.
- [ ] **Step 2: Run them.** They fail.
- [ ] **Step 3: Implement.** The German label is `Modellkatalog auch über HTTP abrufen`, with the hint
  `Nur für Gateways ohne HTTPS. Eine HTTPS-Adresse wird immer per HTTPS abgefragt.` The English label is
  `Fetch the model catalog over plain HTTP too`, with the hint `Only for gateways without HTTPS. An HTTPS
  address is always queried over HTTPS.`
- [ ] **Step 4: Run.** Backend `go test ./...` passes, with the Postgres leg via
  `OP_AI_GATEWAY_TEST_POSTGRES_DSN`. Frontend `npm test`, `npm run build`, `npm run lint` and
  `npm run format:check` pass.
- [ ] **Step 5: Commit** `feat(agents): template switch for fetching the agent catalog over HTTP`.

### Task 6: Start model, the agent model list and the `default_model` skip

**Files:**
- Create: `gateway/backend/internal/portal/service_agent_models.go`
  (`func (s *Service) AgentModels(ctx context.Context, parent auth.Token) []ModelDTO`)
- Modify: `gateway/backend/internal/gateway/portal_model_endpoints.go`. `GET /api/portal/models?agent=1`
  with `X-OP-Run-As-Token` answers `AgentModels(runAs)` in the same response shape. `agent=1` without
  the header is `400 portal.models_agent_requires_run_as`. Combined with `manage` it is the existing
  `portal.models_run_as_conflict`.
- Modify: `gateway/backend/internal/portal/service_agent_sessions.go` (`AgentStartInput.Model string`,
  `AgentStartPlan.Model string`; `PrepareAgentStart` rejects a non-empty model not in
  `AgentModels(parent)` with `ErrAgentModelNotAllowed` → `400 agents.model_not_allowed`)
- Modify: `gateway/backend/internal/gateway/error_map.go`, `agent_chat_endpoints.go`
  (`startAgentChatRun` passes `settings.model`; `launchAgentSession` sets `StartRequest.Model`),
  `chat_run_endpoints.go` (the stored-settings fallback includes `Model`)
- Modify: `gateway/backend/internal/portal/service_agent_chats.go` (`agentChatSettings` keeps `model`)
- Modify: `gateway/backend/internal/acphub/hub.go` (`StartRequest.Model string`; the session gets it),
  `acphub/session.go` (`setup`)
- Test: `portal/service_agent_models_test.go`, `portal/service_agent_sessions_test.go`,
  `acphub/session_test.go` (or the file that tests `setup`), `gateway/agent_chat_endpoints_test.go`,
  `gateway/agent_e2e_test.go` (tag `e2e_agent`)

**Interfaces:**
- Produces: `Portal.AgentModels`, the endpoint `?agent=1`, `settings.model` on agent runs,
  `StartRequest.Model`, `ErrAgentModelNotAllowed`.
- Hub rule in `setup`. With `cfg` = the `session/new` config options:
  - `want := req.Model`;
  - if `want == ""`, then `want = tpl.DefaultModel`, but only if `configOptionHasValue(cfg, "model",
    tpl.DefaultModel)`. Otherwise log at Info `agents: default_model not offered by the agent; skipped`
    with `template_id`, `session_id` and `default_model`, and set `want = ""`;
  - a non-empty `want` is applied as today, and a refusal fails the start `agent_error`.

  `configOptionHasValue(raw json.RawMessage, id, value string) bool` reads ACP select options, both the
  flat `options[].value` and the grouped `options[].options[].value`.

- [ ] **Step 1: Write the failing tests.**
  - `TestAgentModelsIsOpenAIFlavorWithoutImageModel`: rows with flavors `[openai]`, `[anthropic]` and
    `[openai]` named `gpt-image-2` → only the first.
  - `TestPrepareAgentStartRejectsUnreachableModel` → `ErrAgentModelNotAllowed`. A listed model passes,
    and so does an empty one. This covers Review Focus 4.
  - Endpoint: `?agent=1` with the run-as header returns the narrowed list, and without the header it
    returns the 400 above.
  - Hub, against a fake agent:
    - an explicit model is set;
    - with no model, a `default_model` among the options is set;
    - with no model, a `default_model` missing from the options is not set, the start succeeds and the
      log line is present (Review Focus 5);
    - grouped options are read.
  - Chat settings: `model` survives `BindAgentChat`, and a `new_session` without settings reuses it.
  - `e2e_agent`: a start with `settings.model` makes the stub agent receive `set_config_option model`
    with that value.
- [ ] **Step 2: Run them.** They fail.
- [ ] **Step 3: Implement**, following the Interfaces above.
- [ ] **Step 4: Run.** `go test ./...`, `go test -tags e2e_agent -run TestAgentEndToEnd ./internal/gateway/`
  and `golangci-lint run --build-tags e2e_agent,e2e_area` pass.
- [ ] **Step 5: Commit** `feat(agents): choose the session model at start and skip an unoffered
  default_model`.

### Task 7: The model select in the start form

**Files:**
- Modify: `gateway/frontend/src/api/models.ts` (`models(runAsTokenId, {agent: true})` sends `?agent=1`),
  `App.tsx` (`fetchAgentModels(tokenId)`), `components/chat/ChatView.tsx`, `AgentChatView.tsx`,
  `AgentStartPanel.tsx`, `hooks/useAgentChat.ts` (`AgentStartParams.model?: string`, `settingsOf` keeps
  `model`), `api/chat.ts` (`AgentRunBody.settings.model?: string`), `i18n.ts`
- Test: the `AgentStartPanel` tests (create one next to the component if there is none) and the
  `useAgentChat` tests

**Interfaces:**
- Consumes: `GET /api/portal/models?agent=1` (Task 6).
- Produces: `AgentStartPanel` props gain `fetchModels: (tokenId: string) => Promise<ModelDTO[]>`.

- [ ] **Step 1: Write the failing tests.**
  - The select appears after the token select.
  - It lists the models of the chosen token and reloads when the token changes.
  - It preselects `template.default_model` when that model is listed, and otherwise "Agent default".
    The key is `agents.modelAgentDefault`: German `Standard des Agenten`, English `Agent default`.
  - Submit sends `model` only when one is picked.
  - A fetch failure leaves "Agent default" usable.
  - A token with `server_override` shows only "Agent default", the same rule as `ChatStore.tsx:1049-1056`.
- [ ] **Step 2: Run them.** `npm test -- AgentStartPanel` fails.
- [ ] **Step 3: Implement.** The label key is `agents.startModel`: German `Modell`, English `Model`.
- [ ] **Step 4: Run.** `npm test`, `npm run build`, `npm run lint` and `npm run format:check` pass.
- [ ] **Step 5: Commit** `feat(portal): pick the agent's model when starting an agent chat`.

### Task 8: Architecture docs, follow-up issues, cleanup

**Files:**
- Modify: `docs/architecture/cross-cutting/agent-workloads.md`:
  - §3: the `catalog_allow_http` row;
  - §3.1: `op-codex-setup`, the build context, the pins;
  - §4.1 step 4: the start model and the `default_model` skip;
  - §5: the model select and `?agent=1`;
  - §11: the `config.toml` keys, `custom-gateway`, the re-check on a bump.
- Modify: `docs/architecture/reference/api-surface.md` and `openapi.yaml` (`settings.model`, `?agent=1`,
  `agents.model_not_allowed`, `portal.models_agent_requires_run_as`, `catalog_allow_http`),
  `reference/config-env.md` if it lists instance env names, and
  `cross-cutting/development-and-quality.md` (the `agent-image` job: build context, trigger paths, live
  check).
- Modify: `docs/architecture/11-risks-and-technical-debt.md`. The row "Codex reference image is not
  exercised in a live session in CI" now says what the live check covers.
- Delete: `docs/superpowers/` (last step before the PR).

- [ ] **Step 1:** Write the doc changes. `make lint-docs` passes.
- [ ] **Step 2:** File two follow-up issues in English, each with a verified diagnosis:
  - Codex's fixed title model `gpt-5.6-luna`, with the spike evidence: the request, the missing config
    key in `config.schema.json`.
  - Model choice for task and ACP starts, plus `default_model` validated only for length.
- [ ] **Step 3:** Run the full verification:
  - the backend with `go test ./...` and the Postgres leg;
  - golangci-lint on all three modules;
  - the frontend: `npm test`, `npm run build`, `npm run lint`, `npm run format:check`;
  - the entrypoint tests and the image live check;
  - `make sonar-scan`, `make sonar-findings`, `make sonar-branch-findings`, with zero findings on the
    branch.
- [ ] **Step 4:** Delete `docs/superpowers/` and check that `git diff --name-only origin/main...HEAD`
  shows no `docs/superpowers/`. Commit `docs(agents): the Codex agent catalog, features and start model`.
