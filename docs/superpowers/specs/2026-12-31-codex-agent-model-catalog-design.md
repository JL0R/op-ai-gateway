# Codex agent: gateway model catalog, Codex features and model choice at start (#586)

Branch-local design. It is folded into `docs/architecture/` and removed before the pull request.

## Intent

A Codex agent session started from `images/agent-codex` should behave like a Codex that
gateway-connect set up:

- **Models.** Its model picker offers the gateway's models, with Codex metadata (context window,
  reasoning levels), not Codex's bundled catalog.
- **Features.** Image generation and web search are switched on exactly when the gateway grants them to
  the session's token.
- **Model at start.** When an agent chat is started in the portal, the user picks the model the agent
  uses.

Everywhere, only the models that the chosen parent API token may reach are offered. The agent itself
gets this for free: its run token inherits routing, RBAC and limits live from the parent (agent-workloads
§6). The portal offers exactly what the agent's catalog will list (§4, "The model list").

**Why:** today the picker shows Codex's 12 bundled OpenAI models, and codex-acp never asks the gateway.
Gateway-only models, which in practice means local ones, cannot be chosen, and image generation and web
search are never offered. A user who set up Codex with gateway-connect expects the agent to match.

## Evidence (spike, 2026-12-31)

The image was built from `main` (codex-acp 2.16.1, Codex 0.178.0) and driven over ACP stdio against a
loopback stub gateway, the way the hub drives it (`initialize`, `authenticate` method `gateway`,
`session/new`, `session/prompt`). The stub logged every request.

| Case | Setup | Result |
|---|---|---|
| B | as today | The picker shows the 12 bundled models. codex-acp sends no `GET /v1/models`. No `image_gen`, no `web.run` in the tools. |
| A | actor header in the `authenticate` headers | `image_gen` and `web.run` are offered. |
| C | `model_catalog_json` in `$CODEX_HOME/config.toml` | The picker shows only the catalog's visible models (`local-qwen`, `gpt-6.3-astra`). `session/set_config_option model=local-qwen` works, and the request goes out for `local-qwen`. |
| D | C plus `[model_providers.custom-gateway] supports_standalone_web_search = true` | `web.run` without `image_gen`. |
| E | C plus `[model_providers.custom-gateway.http_headers] x-openai-actor-authorization = "op-ai-gateway"` | `image_gen` and `web.run`. The `Authorization` header from `authenticate` is still sent. |

Code facts behind it:

- codex-acp passes `CODEX_CONFIG` to the app-server only per thread (`prepareCodexStartupConfig`). Codex
  reads `model_catalog_json` only at app-server start, so the catalog must be in `config.toml`.
- With the `gateway` auth method, codex-acp names its provider `custom-gateway`
  (`CUSTOM_GATEWAY_PROVIDER_ID`). Codex merges that provider's `config.toml` table with codex-acp's
  `-c` override, which is why D and E work.
- Codex gates the image tool on a non-empty `x-openai-actor-authorization` in `http_headers`
  (`uses_openai_actor_authorization`, Codex 0.178). It offers web search when that header is present or
  `supports_standalone_web_search` is set (`ext/web-search`).
- `@openai/codex` is a dependency of codex-acp, so the native `codex` binary is in the image (for
  example `.../@openai/codex-linux-arm64/vendor/aarch64-unknown-linux-musl/bin/codex`).
- The hub applies `default_model` only after `session/new` (`acphub/session.go` `setup`). Recovery
  (`session/load`/`resume`) applies no model: the agent restores its thread's model itself.

## Goals

1. Before every start, the image builds a Codex model catalog from the gateway's `/v1/models` (run token),
   merged with Codex's bundled catalog, the way gateway-connect does (`BuildCatalog`). It validates the
   catalog with Codex and points `config.toml` at it.
2. In the same step, `GET /v1/codex/features` (run token) sets or removes the actor header and
   `supports_standalone_web_search` on the `custom-gateway` provider, the way gateway-connect's
   `SyncFeatures` does.
3. The portal's agent start form offers a model select, filled from the models of the chosen parent
   token and refreshed when the token changes. The choice is applied to the session instead of the
   template's `default_model`.
4. The backend rejects a start model the parent token cannot reach.

## Non-goals

- Model choice for task starts and external ACP `session/new`. They keep the template's `default_model`.
  An ACP client switches models with its own config-option UI.
- Codex's title request. Codex 0.178 generates a thread title with a fixed model (`gpt-5.6-luna`,
  observed in the spike), even when that model is hidden, and `config.schema.json` has no key for it. A
  gateway that does not serve that model fails the request. Out of scope: a follow-up issue records it.
- Other agent images, and agents other than Codex.
- Changing the hub's `authenticate` contract.

## Anti-goals

- The start fails because of the catalog step. A failed fetch, merge or validation logs a warning on
  stderr, and the agent starts with what was there before (see Failure behaviour).
- Anything on stdout before `codex-acp` other than the existing single `_op/startup` failure line. The
  relay carries ACP only.
- The run token in argv, in a log, or in a file it is not already in. It is already in the process
  environment and, for an image with a repository, in `.git/config`.
- A start model outside the parent token's models, whether through a crafted request or a stale form.

## Constraints

- codex-acp 2.16.1 and Codex 0.178.0 are pinned. `custom-gateway` is a codex-acp internal constant and
  the `config.toml` merge is Codex behaviour: both go into the image README's pin note as things to
  re-check on every bump. The CI live check below guards them.
- gateway-connect imports nothing from the gateway, and the gateway imports nothing from gateway-connect.
  The new program lives in the gateway-connect module.
- A run token is valid only on `/v1/`, `/mcp`, `/vault/v1/`, `/git/` and `/broker/`. Both
  `/v1/models` and `/v1/codex/features` are under `/v1/`. `/v1/codex/features` requires `gateway:use` or
  `llm:invoke` (`requireAnyScope`); a run token acts with its parent's scopes.
- `CODEX_HOME` is `/home/node/.codex`. A template with `state_dir` syncs it as the state area, so the
  catalog file and `config.toml` persist between runs of the same session and must be rewritten on every
  start.
- Agent start must stay well within the hub's 10-minute start limit. The catalog step gets its own time
  budget.

## Approaches

- **A. A catalog program in the image, reusing gateway-connect's code (chosen).** Every input is
  available inside the container: the run token, the gateway URL and the `codex` binary. It reuses
  proven code (`FetchModels`, `BuildCatalog`, `BundledCatalog`, `ValidateCatalog`, `FetchFeatures`, the
  app-server `config/batchWrite`). The cost is a multi-stage Dockerfile built from the repository root.
- B. The gateway builds the catalog. Rejected: the gateway does not know the bundled catalog of the
  Codex version inside the image, and the catalog is too large for the 256 KiB environment cap.
- C. The hub sends `providers/set`, and the gateway adds `x_air` to `/v1/models`. Rejected: it ties the
  gateway to a JetBrains AIR extension contract and needs a `behavesAs` per model.

The user chose A and asked for the features sync and the model choice at start.

## Design

### 1. The catalog program (gateway-connect module)

- **The program.** A non-interactive program in the gateway-connect module, for example
  `gateway-connect/cmd/op-codex-setup`, with no prompts. Its stderr lines are English.
- **Catalog text in English (my call).** `BuildCatalog` writes German model descriptions
  (`"Modell-ID: "`, `"Lokales Modell über %s. Kontext: …"`). The agent's picker reaches English portal
  users too, so the program gets English texts: `BuildCatalog` gains a text parameter (or an options
  struct), and gateway-connect keeps passing its German texts unchanged. Error texts from reused helpers
  that reach the stderr warning may stay German; the summary line and the program's own messages are
  English. It reuses
  `internal/target/codex`. Exported helpers may be added there; the interactive gateway-connect behaviour
  stays as it is.
- **Inputs (environment):**
  - `OP_GATEWAY_URL` (the origin; `/v1` is appended) and `OP_RUN_TOKEN`;
  - `CODEX_HOME` (default `$HOME/.codex`);
  - the `codex` binary, from `CODEX_PATH`, else the one bundled with the globally installed codex-acp.
    The image may set `CODEX_PATH` explicitly.
- **Steps:**
  1. `GET <gw>/v1/models` and `GET <gw>/v1/codex/features` with `Authorization: Bearer <run token>`. A
     `404` from features means "nothing offered", as in gateway-connect.
  2. `codex debug models --bundled`.
  3. The previous catalog, `$CODEX_HOME/op-gateway-models.json`, is read if present (a state area brings
     it back) and passed as `existing` to `BuildCatalog`, as gateway-connect passes its previous local
     catalog.
  4. `BuildCatalog(rows, bundled, existing, providerName)`. The builder picks the provider name that
     gateway-connect's model descriptions expect, for example `op-ai-gateway`, the hub's `providerName`.
  5. `ValidateCatalog`, then an atomic write of `op-gateway-models.json` (`0600`).
  6. `config.toml` edits through the app-server `config/batchWrite`, as gateway-connect makes them:
     - `model_catalog_json` = the file's path;
     - `model_providers.custom-gateway.http_headers.x-openai-actor-authorization = "op-ai-gateway"` when
       `image_generation` is true, otherwise that key is removed;
     - `model_providers.custom-gateway.supports_standalone_web_search = true` when `web_search` is true,
       otherwise that key is removed;
     - no `Authorization` header, no `base_url` and no `model_provider`: those come from `authenticate`.
- **Output.** Only to stderr: one summary line (model count, image on or off, search on or off) or the
  warning. Exit code 0 on success, non-zero on failure. It never prints the token.
- **Plain HTTP is a template switch (user's decision).** gateway-connect's `providerURL` refuses
  `http://` except on a loopback host. The program follows this rule:
  - an `https://` gateway URL is always queried over HTTPS, and there is never a fallback to HTTP;
  - an `http://` URL on a loopback host is allowed, as in gateway-connect;
  - any other `http://` URL is used only when the template allows it. Otherwise the catalog step is
    skipped with a stderr warning that names the switch.

  The switch is a new agent-template field, for example `catalog_allow_http` (default off). It is set
  when the template is created and can be edited later. It reaches the instance as
  `OP_CATALOG_ALLOW_HTTP=1` (`OP_*` names are gateway-owned) and affects only new sessions, since the
  environment is built per session. It needs:
  - a migration for all three store drivers, verified with the Postgres leg;
  - the template API field, documented in `openapi.yaml`;
  - a checkbox in the portal's template editor, with German and English strings;
  - a line in agent-workloads §3.

  The interactive gateway-connect keeps its rule unchanged.
- **Time budget.** About 20 seconds in total. The builder sets the exact timeouts.

### 2. The image

- **Dockerfile.** A Go build stage (a `golang` image pinned by digest, like the node base) builds the
  program from `gateway-connect/`, and the final stage copies it to `/usr/local/bin/`. The build context
  becomes the repository root: `docker build -f images/agent-codex/Dockerfile .`. CI's `agent-image` job,
  the image README and development-and-quality change accordingly. A `.dockerignore` (or a narrow COPY)
  keeps the context small.
- **Entrypoint.** Every `exec codex-acp` path (today three) first runs the program, through one function,
  so that no path is missed:
  - it runs only when `OP_GATEWAY_URL` and `OP_RUN_TOKEN` are set;
  - its stdout is folded into stderr;
  - a non-zero exit is logged on stderr and the start continues.
- **Tests.** `entrypoint_test.sh` stubs the program like it stubs `git` and `codex-acp`. It checks that
  every start path calls it, that a failure does not stop the start, and that stdout stays clean.

### 3. Failure behaviour

- The fetch, merge, validation or write fails: a warning goes to stderr and `config.toml` and the
  previous catalog stay as they are, so a state area keeps its last good catalog. With no previous
  catalog, the agent offers Codex's bundled models, as today. Nothing is half-written: the catalog file
  and the `config.toml` edit are each atomic, and the file is written before `config.toml` points at it.
- `/v1/codex/features` fails but the models succeed: the catalog is installed and the feature keys stay
  as they were. The builder may choose to treat this as one failure instead, and must say which.
- The gateway lists no model: the builder follows gateway-connect's handling of an empty list.

### 4. Model choice at start (portal and backend)

- **The model list.** The select and the backend check use one server-side function: the models the
  agent's catalog will list for the parent token. These are the rows `/v1/models` returns for it
  (`Portal.Models(parent)` narrowed to the OpenAI flavor, `openAIModelDTOs`), minus `gpt-image-2`, which
  `BuildCatalog` drops (`validateRows`, `imageModel`). The gateway cannot import gateway-connect, so the
  `gpt-image-2` rule is written twice; a comment on each side names the other, and a test pins the
  gateway's copy. `GET /api/portal/models` is not used as is, because it also returns Anthropic-only
  rows, groups and other roles. The endpoint shape (a new route, or a parameter on an existing one) is
  the builder's call. The session-only and run-as-token authorization stays as in `GET /api/portal/models`
  (`AuthorizeRunAsToken`).
- **Frontend.** `AgentStartPanel` gets a model select after the parent-token select. It is filled from
  that list and reloaded on every token change. The fetcher is threaded `ChatView` → `AgentChatView` →
  `AgentStartPanel`. Preselected is the template's `default_model` when the token's list contains it;
  otherwise the select shows "Agent default", which sends no model. While the list loads or after it
  fails, the form can still start with "Agent default". German and English strings are added together.
- **Request.** `settings.model` is added to the agent run body (`AgentStartParams`, `AgentRunBody`). The
  `model` field of `ChatRunSettings` already exists. `agentChatSettings` adds it to its whitelist, so the
  chat keeps the choice and a "new session" in that chat preselects it.
- **Validation.** `PrepareAgentStart` checks a non-empty model against the same function, in-process. A model the parent cannot reach fails the start with a new stable code,
  `400 agents.model_not_allowed`, before anything is started.
- **Apply.** `acphub.StartRequest` gets `Model`. `setup` applies it in place of `tpl.DefaultModel` and in
  the same way: `session/set_config_option model`, only when the agent offers a `model` option. A
  refusal fails the start `agent_error`, as a refused `default_model` does today.
- **An unreachable `default_model` is skipped (user's decision).** With the gateway catalog, bundled
  models the gateway does not serve are hidden, so a template's `default_model` can be missing from the
  agent's `model` option. When no start model was sent, the hub applies `tpl.DefaultModel` only if it is
  among the values of the `model` config option that `session/new` returned. Otherwise it skips it, logs
  that (template, session, the skipped value), and the agent keeps its own default, the first visible
  catalog model as the spike showed. This holds for every origin (portal, task, ACP). A start model the
  user chose is applied as before: the backend has already checked it, and a refusal still fails the start
  `agent_error`.
- **No session column.** Recovery does not re-apply a model, and the agent restores its thread's model
  through `session/load`, so the session row needs no model field and no migration is needed. The chat
  settings keep the choice for the UI.
- **Tokens with a `server_override`.** `ChatStore` deliberately skips the scoped listing for such tokens.
  The start form uses the same rule. Where the scoped list is skipped, the select offers only "Agent
  default", and the backend check still applies to a model sent anyway.

### 5. Documentation

To be folded into `docs/architecture/`:

- agent-workloads: §3.1 (the image runs the catalog program before codex-acp), §4.1 step 4 (start model
  versus `default_model`), §5 (the model select), §11 (the `config.toml` keys, `custom-gateway`, the pin
  re-check);
- reference: api-surface and `openapi.yaml` (`settings.model`, `agents.model_not_allowed`);
- development-and-quality: the `agent-image` CI job's build context and the live check;
- the image README: the new step, the pin note, and the build command.

## Testing

- **The program.** Go unit tests with an `httptest` gateway and gateway-connect's existing fake `codex`
  (`testdata/fakecodex`):
  - the catalog is installed and `config.toml` edited;
  - the feature keys are set and removed in all four combinations;
  - a failed fetch leaves files untouched;
  - `https` is never downgraded, a non-loopback `http` URL is refused without the switch and accepted
    with it;
  - nothing is written to stdout, and the token appears in no output.
- **Entrypoint.** `entrypoint_test.sh` covers every start path, a failing program and clean stdout.
- **Backend.**
  - The template field round-trips on every store driver (Postgres leg included), and `OP_CATALOG_ALLOW_HTTP`
    is set exactly when it is on.
  - `PrepareAgentStart` rejects an unreachable model with `agents.model_not_allowed`.
  - The hub applies `StartRequest.Model` over `DefaultModel`.
  - The `e2e_agent` suite starts a session with a model and checks the stub agent's
    `set_config_option`.
- **Frontend.** The select lists the token's models, reloads on a token change, preselects
  `default_model` only when it is listed, and sends `settings.model`. `npm run format:check` too.
- **CI live check (agent-image job).** The spike as a CI step: run the built image against a loopback
  stub gateway with two models and features on, then assert three things: the `model` option lists
  exactly the stub's models, a prompt with a gateway-only model reaches the stub with that model, and
  `image_gen` and `web.run` are offered. This guards the `custom-gateway` and `config.toml` coupling on a
  version bump. The spike scripts (`/tmp/spike586/stub.py`, `drive.py`) are the starting point.

## Left to the builder

- The program's name and package layout, and which gateway-connect helpers to export.
- Exact timeouts within the 20-second budget, and the summary line's wording.
- Whether a features failure counts as a failure of the whole step (see Failure behaviour; say which).
- How the CI live check gets Python or another stub on the runner (the image has none).
- The provider name passed to `BuildCatalog`.

## Follow-ups (issues, not this branch)

- Codex's fixed title model (`gpt-5.6-luna`): the request fails on a gateway that does not serve it.
- Model choice for task starts (`agentTaskRequest`) and, if wanted, ACP `_meta.gateway.model`.
- `default_model` is validated only for length (`service_agent_templates.go`), not against the
  template's reachable models.
