# GitHub Copilot clients through the gateway — design

Date: 2026-12-14. Branch `feat/copilot-clients`.
Research with sources: `.superpowers/research/2026-12-13-copilot-clients.md` (git-ignored working copy;
the facts this design relies on are restated here).

## Intent

The owner runs Claude Code and Codex through the gateway today, set up by `gateway-connect`. They want
the GitHub Copilot *harnesses* — Copilot CLI, Copilot Chat / agent mode in VS Code, and the GitHub
Copilot desktop app — to run through the gateway the same way: every gateway model (local models,
Anthropic and OpenAI subscriptions, and the GitHub Copilot seat's own models as `gh/…` through the
Copilot vendor from PR #484) is selectable in those clients, and every request is attributed to the
gateway API token the client was connected with.

**Gateway-only is a goal, not a nicety:** while a client is in gateway mode it must not be possible to
send a request directly to GitHub Copilot by accident (wrong model in the picker, a utility task, a
subagent). Where a client makes that impossible to enforce (the desktop app), the user is told so.

## Goals

1. `gateway-connect` gains three targets: `copilot-cli`, `vscode`, `copilot-app`, with the existing
   actions `setup` / `on` / `off` / `update` and status, in the style of the `claude-code` and `codex`
   targets.
2. VS Code offers two modes, chosen at `setup` (and switchable later):
   - **BYOK mode:** the built-in "Custom Endpoint" provider configured in `chatLanguageModels.json`.
   - **Extension mode:** an own VS Code extension from this repository, a language-model chat provider
     "OP AI Gateway", installed by `gateway-connect`.
   Exactly one mode is active; switching disables the other so no model appears twice.
3. Chat and agent mode work with tool calling and streaming on every listed chat model.
4. Gateway-only in VS Code and Copilot CLI (see Constraints for the mechanism).
5. Usage is attributed to the API token used by the client (one token per client is recommended, not
   enforced).

## Non-goals

- Inline completions / ghost text (follow-up project: an `InlineCompletionItemProvider` in the
  extension plus a FIM-capable gateway endpoint).
- Embeddings / semantic search in VS Code.
- Impersonating GitHub's Copilot API (`overrideCapiUrl`, `overrideProxyUrl`, TLS interception,
  `COPILOT_API_URL`), the GHES copilot-proxy, or GitHub OAuth.
- Publishing the extension to the VS Code Marketplace.
- Copilot as an inbound client of the Copilot vendor's billing semantics (premium requests etc.) — the
  gateway bills what it bills today.

## Anti-goals (would make this a failure even if it works)

- A client in gateway mode silently sending requests straight to GitHub.
- A gateway API token written somewhere world-readable or into shell history / process lists.
- Breaking an existing manual VS Code or Copilot CLI configuration the user had (every write is backed
  up and reversible with `off`, like the existing targets).

## Facts this design relies on (from the research, Dec 2026)

- **Copilot CLI** (1.0.125) supports BYOK officially: `~/.copilot/providers.json` (or
  `COPILOT_PROVIDERS_CONFIG`) with `providers[]` (`name`, `type` openai|azure|anthropic, `baseUrl`,
  `wireApi` completions|responses, `bearerToken`|`apiKey`|`apiKeyCommand`, `headers`) and `models[]`
  (`id`, `provider`, `wireModel`, `name`, token limits, `capabilities.supports.{toolCalls, streaming,
  vision, thinking, reasoning_effort}`). Models must support tool calling and streaming. Declared models
  appear next to the subscription models. `COPILOT_OFFLINE=true` makes the CLI talk only to the
  configured provider; GitHub sign-in is optional with BYOK. The CLI also picks up `GH_TOKEN` /
  `GITHUB_TOKEN` / `COPILOT_GITHUB_TOKEN` from the environment.
- **VS Code** (1.150, Copilot Chat built in): Custom Endpoint groups in `chatLanguageModels.json`
  with per-model `id`, `name`, `url`, `apiType` (chat-completions|responses|messages), `toolCalling`,
  `vision`, `maxInputTokens`/`contextWindow`, `maxOutputTokens`, `thinking`, `statefulResponses`,
  `requestHeaders`. The key is meant to be a `${input:…}` reference backed by VS Code secret storage.
  The stable API `vscode.lm.registerLanguageModelChatProvider` lets an extension provide models to
  the chat picker. BYOK chat works without GitHub sign-in. The Business/Enterprise policy "Bring Your
  Own Language Model Key in VS Code" governs both BYOK and extension models; **the owner checked: it
  works for their seat.**
- VS Code's default "Copilot harness" (Agent Host) takes BYOK models only with the experimental
  setting `chat.agentHost.byokModels.enabled`; whether extension-provided models work there is
  unverified. The older "Local" harness works without it and is removed in February 2027.
- VS Code has no setting that hides only the Copilot models; signed out, the picker still lists them
  but they cannot send (microsoft/vscode#341297).
- **GitHub Copilot app** (desktop) supports BYOK providers (OpenAI-compatible, Anthropic, …) configured
  in its UI; credentials go to the system credential store; GitHub sign-in is mandatory. Where it keeps
  the non-secret provider config is undocumented (it builds on the CLI's provider support).
- The gateway's `/v1/models` lists the OpenAI-flavor models with `capabilities.{vision, image,
  image_edit, trained_for_tool_use}`, `context_length` and reasoning metadata, but not which native
  wire (Messages / Responses / chat completions) a model is served on.

## Approaches considered (for the VS Code extension's request path)

- **A. Extension as a configurator of the built-in Custom Endpoint** — little code, VS Code speaks the
  protocols; but it is nearly the BYOK mode automated, and VS Code does not sanction extensions
  editing that configuration (fragile).
- **B. Own language-model provider; each model on its native wire** — the extension issues requests
  itself: Claude-family models over Anthropic Messages, OpenAI models over Responses, everything else
  over chat completions, chosen from metadata the gateway publishes. Lossless thinking, caching and
  tool calls; live model list; can detect and warn about the direct Copilot path. Most code; depends on
  the harness spike.
- **C. Own provider, chat completions only, gateway translates** — less code, but loses Claude thinking
  signatures / caching in long agent sessions.

**Chosen: B** (owner agreed). It matches the Copilot vendor's "each model on its native wire" decision.

## Design

### 1. Gateway

- **Model metadata:** the owner decided that `/v1/models` is extended with whatever the three clients
  need to declare a model correctly, so that `gateway-connect` and the extension never hard-code
  per-model knowledge. At least: the native wire(s) a model is served on (e.g.
  `"api": ["messages"]` / `["responses"]` / `["chat_completions"]`), the model kind (chat vs.
  embedding/image/audio, so clients list chat models only), `max_output_tokens` where known, and
  whether the model supports thinking / reasoning effort (partly present today as reasoning metadata).
  Tool calling, vision and `context_length` already exist. Exact key names and values are the
  builder's call, documented in `api-surface.md` and `openapi.yaml`. Existing keys and the default
  listing stay unchanged (additive only, so current clients are unaffected). See "Wire metadata and
  listing" below for what the wire field means and which rows the clients see.
- **Conformance:** stub-checked conformance of streaming + tool calling on all three wires as the
  Copilot clients use them (Copilot CLI via `copilot -p` with an isolated `COPILOT_HOME`, VS Code via
  the extension's own tests), in the style of the existing Claude Code / Codex stub checks. Fix what
  the checks find (e.g. `statefulResponses: false` needs a gateway that ignores or rejects
  `previous_response_id` cleanly).
- **Attribution:** nothing new is needed beyond the bearer token; the clients may add an identifying
  header (`X-OP-Client: copilot-cli|vscode|copilot-app`) if the gateway already records a client label
  (builder: check; do not add a new column for this alone).

### 1a. Wire metadata and listing *(calls made in design, correctable)*

- The served-flavor logic cannot supply the wire: it reports `{openai, anthropic}` for almost every
  vendor row because the gateway translates between them, and `openai` does not tell Responses from
  chat completions. The wire field therefore comes from the dispatch target: provider / masquerade
  type, the Copilot row's `Endpoints`, and a local app's `ResponsesMode` / `MessagesMode` (a
  passthrough mode makes that wire native for the local model too).
- Meaning: the item lists the endpoints that accept the name and marks one **native** wire, the one the
  gateway forwards without translation. Clients send on the native wire. A model group, a name shared
  between a vendor and a local model, or any name whose backend can differ per request gets a native
  wire only when every possible backend shares it; otherwise none is marked and clients use chat
  completions (the gateway translates). Cost if wrong: such mixed names lose thinking/caching, nothing
  fails.
- Listing: the default `/v1/models` keeps listing openai-flavor rows only (opencode and the Codex
  catalog must not see anthropic-only names). An opt-in query parameter (name is the builder's call)
  returns every chat row of both flavors with the wire metadata; `gateway-connect` and the extension
  use it. Generated Claude alias rows (`original_model_id`) are left out of the Copilot clients' lists
  so no model appears twice.

### 2. `gateway-connect` target `copilot-cli`

- `setup`: asks for the token like the other targets; writes a provider `op-ai-gateway` into
  `~/.copilot/providers.json` (respecting `COPILOT_HOME`/`COPILOT_PROVIDERS_CONFIG`), one entry per
  gateway chat model with its native wire (`type: anthropic` for Messages models, `type: openai` with
  `wireApi: responses` or `completions` otherwise — one provider entry per wire if the file requires
  it), `bearerToken` = the token, capabilities and limits from `/v1/models`. Models are declared
  explicitly (the CLI's own listing path is undocumented).
- **Gateway-only:** `on` makes the CLI offline-only (`COPILOT_OFFLINE=true`) — through a persistent
  setting if the CLI has one (spike 1c checks `settings.json`). Otherwise the owner decided that `setup`
  offers both and the user picks (a flag for non-interactive use): (a) a small `copilot` wrapper placed
  ahead of the real binary on PATH that sets `COPILOT_OFFLINE=true` and execs the real CLI (enforced;
  removed by `off`), or (b) warn-only: `setup` prints the line to set and `status` warns while it is
  missing. gateway-connect never edits shell startup files.
  `status` warns when `GH_TOKEN` / `GITHUB_TOKEN` / `COPILOT_GITHUB_TOKEN` are set in a way that would
  re-enable the GitHub path. `off` removes the provider and the offline setting (plain GitHub Copilot
  again); there is no mixed "gateway models plus GitHub" state. Like the existing targets, `on`/`off`
  use the per-key `gateway-switch-state.json` pattern, not a whole-file restore, so the user's later
  edits survive.
- `update`: refreshes the model list.

### 3. `gateway-connect` target `vscode`

- Finds VS Code (`code` on PATH; stable and Insiders; user-data dir per OS; respects a `--vscode-*`
  flag like `--codex-home`). Remote/WSL/Codespaces are out of scope for the first version.
- `setup` asks for the mode (BYOK or Extension; flag `--mode`), then:
  - **BYOK:** writes a Custom Endpoint group "OP AI Gateway" into the user profile's
    `chatLanguageModels.json`: per-model `url` (gateway `/v1/messages`, `/v1/responses` with
    `statefulResponses: false`, or `/v1/chat/completions`), `apiType`, `toolCalling: true`, vision,
    limits. *(Changed after the VS Code spike.)* The owner chose a plain-text key like Codex, but VS Code
    resolves a Custom Endpoint key only from its own secret storage, set through its model-management
    UI; a written key is ignored. So `setup` writes the group without a key and tells the user to enter
    the token once in VS Code; `update` asks for the token to refresh the models and never stores it.
  - **Extension:** installs the VSIX (see 5) with `code --install-extension`, then hands the token to
    the extension (see 4) and removes any BYOK group it wrote earlier.
- **Gateway-only (both modes):** user `settings.json` gets `chat.agentHost.byokModels.enabled: true`
  and the utility-model settings (`chat.utilityModel`, `chat.utilitySmallModel`,
  `chat.byokUtilityModelDefault`) pointed at gateway models; `setup`/`on` tell the user to sign out of
  GitHub Copilot in VS Code once (Accounts menu), because no setting can hide the Copilot models.
  `off` reverts only the keys gateway-connect set (switch-state pattern as above) and removes the
  group / disables the extension.
- Writes to `settings.json` and `chatLanguageModels.json` preserve the user's other content and
  comments (both are JSONC) and are backed up like the existing targets' writes.

### 4. VS Code extension (`vscode-extension/` in this repo, TypeScript)

- Contributes a language-model chat provider (vendor id e.g. `op-ai-gateway`, display name
  "OP AI Gateway") via `vscode.lm.registerLanguageModelChatProvider`.
- **Models:** live from `GET /v1/models` (refresh on start, on a command, and on a timer); maps
  id/name/context/output limits/tool calling/vision; chat models only.
- **Requests:** per model on its native wire (Messages / Responses / chat completions) with streaming,
  text, tool calls and tool results, image input where the model has vision, thinking parts where the
  API allows; cancellation via the VS Code token; token counting approximated (the provider API
  requires `provideTokenCount`).
- **Token:** kept in `SecretStorage`. In Extension mode the extension refreshes its model list and
  updates itself (version check + VSIX download from the gateway) with that token, so `gateway-connect
  update` has nothing to do there (owner decision). Handoff from gateway-connect: a one-time file in the extension's
  global-storage directory, mode 0600, which the extension reads on activation, moves into
  SecretStorage and deletes. A command "OP AI Gateway: Sign in" lets the user paste a token manually;
  "Sign out" removes it. The token never appears in a URI, a command line or a log.
- **Gateway-only guard:** on activation and when models change, the extension checks whether GitHub
  Copilot models are usable (`vscode.lm.selectChatModels({vendor: 'copilot'})` or an equivalent
  check) and, if so, shows a persistent warning (status bar + one notification) that the direct
  GitHub path is active.
- **Status:** status-bar item with gateway reachability and the signed-in state.
- Built and packaged (`vsce package`) in CI; tests with the VS Code extension test runner where
  practical, pure-TypeScript unit tests for the wire mapping otherwise.

### 5. Distribution of the extension

- The gateway serves the VSIX like the `gateway-connect` binaries
  (`/api/connect/v1/download/vscode-extension`, token-authenticated). `gateway-connect` downloads it
  during `setup` in Extension mode; later versions the extension fetches itself (see 4).
- *(Call made in design, correctable.)* The VSIX is built at image build time in a Node stage of
  `Dockerfile.agent-builder` (npm dependencies and `vsce` baked in, so deploys stay offline) and copied
  into the `agent-bin` volume at deploy like the binaries. Its version is the gateway build version;
  the extension reinstalls itself when the gateway offers a different version.

### 6. `gateway-connect` target `copilot-app`

- First a spike: does the app read `~/.copilot/providers.json` (or another file `gateway-connect` can
  write)? If yes, `setup` writes it like `copilot-cli`; the key still has to be entered in the app,
  because it lives in the system credential store.
- If not: `setup` prints the values to enter in Settings → Model providers (provider type, base URL,
  model ids) and verifies the token against the gateway; `status` reports "manual".
- Gateway-only cannot be enforced (sign-in mandatory, Copilot models stay in the picker); `setup`
  says so plainly.

## Delivery order (phases)

1. Spikes (throwaway): (a) extension-provided models in VS Code's Copilot harness; (b) Copilot app
   provider-config location; (c) Copilot CLI persistent offline setting. Their results can change
   §3/§4/§6 and are recorded before phase 2.
2. Gateway: `/v1/models` wire metadata + conformance checks with Copilot CLI.
3. `gateway-connect` `copilot-cli`.
4. `gateway-connect` `vscode` BYOK mode.
5. VS Code extension + VSIX build/serve + `gateway-connect` `vscode` Extension mode.
6. `gateway-connect` `copilot-app`.
7. Docs: `gateway-connect/README.md`, `docs/architecture` (an ADR for the client integrations and the
   extension; api-surface for the model metadata and the VSIX download).

## Left to the builder

- Exact JSON key names for the wire metadata; `X-OP-Client` only if a client label already exists.
- Extension packaging details (publisher id, activation events, refresh interval).
- How gateway-connect locates VS Code's user-data directory per OS and handles portable installs.
- Mapping VS Code's `LanguageModelChatMessage` parts to each wire, within the requirements above.
