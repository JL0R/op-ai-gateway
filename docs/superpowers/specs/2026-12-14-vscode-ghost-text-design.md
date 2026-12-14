# VS Code ghost text through the gateway — design

Date: 2026-12-14. Branch: `feat/vscode-inline-completions`. Builds on ADR-147 (Copilot clients,
VS Code BYOK and Extension modes) and ADR-148 (reasoning effort in VS Code).

## Intent

Inline code completions ("ghost text") in VS Code come from a gateway model, are attributed to
the gateway token, and nothing reaches GitHub Copilot by accident. Today ghost text is out of
scope (ADR-147), so a user who is signed in to GitHub gets Copilot's completions straight from
GitHub, and a signed-out user gets none.

The owner wants both completion styles, chosen per user:

- **A — fill-in-the-middle (FIM)** with a coder model that supports it: fast, accurate on code
  fragments. The owner runs no FIM model today, so A must be complete and tested but will first
  be used live with a model started for the check.
- **B — chat prompt** with any existing gateway chat model (local or vendor): works now, slower.
- **C — GitHub Copilot's own completion model through the gateway** (added after the first
  round): the gateway's Copilot vendor account serves Copilot's FIM completion models, so a user
  gets Copilot-quality ghost text via VS Code → gateway → Copilot, attributed to the gateway token.
  On paid Copilot plans code completions do not consume premium requests (Free: 2000/month).

## Findings this design rests on (verified 2026-12-14, VS Code 1.150, bundled Copilot 0.78.0)

Verified against a loopback stub in an isolated VS Code profile (`--user-data-dir`,
`--extensions-dir`) with a throwaway extension, and by reading the bundled Copilot code:

1. Copilot's completions and next edit suggestions (NES) cannot be pointed at another endpoint
   by an external user. The only URL settings (`github.copilot.advanced.debug.overrideProxyUrl`
   / `internal.completionsUrl`, `github.copilot.chat.advanced.inlineEdits.xtabProvider.url` and
   `.apiKey`) are flagged `valueIgnoredForExternals`, and ADR-147 rejects impersonating GitHub's
   API anyway. BYOK models serve chat only.
2. Signed out of GitHub, the built-in Copilot extension does not activate (also with a BYOK
   Custom Endpoint group configured), so it sends no completion requests.
3. Signed in, Copilot's unified inline provider returns nothing when the language's entry in
   `github.copilot.enable` (else `"*"`) is `false` **and** `github.copilot.nextEditSuggestions.enabled`
   is `false` (read from the bundle; not run signed in, since that needs a GitHub account).
4. A third-party `InlineCompletionItemProvider` (stable API, VS Code 1.104 floor is fine) shows
   ghost text next to the built-in Copilot; the stub received its request.
5. VS Code calls the provider on **every keystroke** and cancels the previous call's token on the
   next keystroke; there is no debounce in the core. With a 200 ms provider-side wait, 13 keys
   typed at 150 ms intervals produced exactly one upstream request.
6. The gateway has no completion route today and the model listing does not say which models
   can do FIM.
7. Signed in, Copilot's ghost text is a FIM call in OpenAI's legacy completions shape (`prompt`,
   `suffix`, `max_tokens`, `temperature`, `top_p`, `n`, `stop`, `stream`, plus an `extra` object)
   to `<proxy>/v1/engines/<model>/completions`, where `<proxy>` is the token exchange's
   `endpoints.proxy` (e.g. `https://proxy.individual.githubcopilot.com`), with header
   `Openai-Intent: copilot-ghost`. Completion models are the entries of Copilot's `/models` with
   `capabilities.type: "completion"`; the user's pick is `github.copilot.selectedCompletionModel`.
   The gateway's Copilot vendor (ADR-145) keeps only chat/decisions/image models today, stores only
   `endpoints.api`, and validates that host strictly because it receives the Copilot bearer.

## Goals

- The OP AI Gateway VS Code extension provides inline completions from a gateway model the user
  picks, or none ("off", the default).
- A FIM-capable model is called on a new gateway route `POST /v1/completions` (prompt + suffix);
  any other chat model is called with a chat prompt on its existing native wire.
- The gateway knows which mappings can do FIM (capability verdict `fim`) and says so in
  `/v1/models` (`capabilities.fim`).
- The gateway's Copilot vendor account serves Copilot's completion models on `/v1/completions`
  (listed as `kind: "completion"`, `capabilities.fim: true`).
- gateway-connect switches Copilot's own completions and NES off in both VS Code modes and
  restores them on `off`.
- The Extension mode becomes the recommended VS Code mode.

## Non-goals

- Next edit suggestions (edits away from the cursor) through the gateway.
- Streaming on `/v1/completions` (refused in this version, see Gateway).
- FIM for vLLM, SGLang, TGI, LiteLLM, custom targets and vendors other than GitHub Copilot (they
  need a per-model FIM template or have no FIM API). A later step.
- Gateway-side FIM emulation over chat (approach 1, rejected below).
- Ghost text in BYOK mode, or removing BYOK mode.
- Neighbouring-file or symbol context (llama.cpp `input_extra`, Copilot-style context
  providers). Only the current document goes into the prompt.
- Named VS Code profiles (unchanged from ADR-147).

## Anti-goals

- A completion request that reaches GitHub while the gateway is on, through our setup.
- A request per keystroke, or requests that keep running after the user typed on.
- Notification spam when the completion model fails; failures show in the status bar and the
  output channel.
- Turning ghost text on by itself and spending tokens the user did not choose to spend.

## Approaches

1. **Gateway does both.** The extension always calls `/v1/completions`; the gateway relays FIM
   models and emulates FIM over a chat call for every other model. One API, other FIM clients
   (Continue etc.) would get chat-backed ghost text too. But it is the much larger gateway part
   (an emulation mode, prompt logic, tests per upstream kind), and emulated calls are billed as
   completions though a chat model ran.
2. **Split (chosen).** `/v1/completions` is a pure FIM relay for mappings with `fim: yes`. The
   chat-prompt path lives in the extension, which already speaks every model's native wire
   (Messages, Responses, Chat Completions, with caching on vendor models). The gateway grows by
   one narrow route; prompt changes still ship with each gateway build through the extension's
   self-update. Only our extension gets chat-backed ghost text.
3. **Chat prompt only, FIM later.** Fastest to ship, but the owner wants both.

The owner chose approach 2, and then added path C (Copilot's completion model as a vendor FIM
model behind the same route). The owner also decided: BYOK stays a chat-only mode without ghost
text; the Extension mode carries ghost text and becomes the recommended mode; whether to remove
BYOK altogether is a separate decision.

## Design

### Gateway: `POST /v1/completions`

- **Routes:** `POST /v1/completions` and `/openai/v1/completions`, bearer-only (like
  `/v1/decisions`), scope `gateway:use` | `llm:invoke`.
- **Request** (subset of OpenAI's legacy completions): `model` (required), `prompt` (required,
  a string; an array is refused), `suffix` (string, optional, empty allowed), `max_tokens`,
  `temperature`, `top_p`, `stop` (string or array of strings), `stream` absent/`null`/`false`
  (`true` → `400 completions.stream_unsupported`). Unknown fields are ignored, not forwarded.
- **Admission:** the request carries the capability `fim`; only a mapping with a `fim: yes`
  verdict whose effective kind is `llama_cpp`, `llama_swap` or `ollama` (directly or as an
  agent-launched runtime spec) is a candidate; otherwise `404 routing.model_not_capable`
  (`routing.no_model_route` for an unknown name), exactly like the other capability-gated routes.
  Vendor accounts are candidates only for GitHub Copilot completion models (path C, below).
  Groups and aliases resolve as on the other routes.
- **Dispatch per kind:**
  - `llama_cpp`, `llama_swap`: `POST /infill` with `input_prefix` = prompt, `input_suffix` =
    suffix, `n_predict` = max_tokens, `temperature`, `top_p`, `stop`, `stream: false` (llama-swap
    also gets `model`). The answer's `content`, `stop_type`/`stopped_*`, `tokens_evaluated` and
    `tokens_predicted` become the OpenAI answer.
  - `ollama`: `POST /api/generate` with `model`, `prompt`, `suffix`, `stream: false`,
    `options: {num_predict, temperature, top_p, stop}`; `response`, `done_reason`,
    `prompt_eval_count`, `eval_count` become the OpenAI answer.
- **Answer:** `{id, object: "text_completion", created, model, choices: [{index: 0, text,
  finish_reason: "stop"|"length"}], usage: {prompt_tokens, completion_tokens, total_tokens}}`;
  `model` is the requested name. Upstream errors keep their status with a gateway error body
  (`completions.upstream_error`).
- **Usage:** one usage row per call with the upstream path as `provider_path` (`/infill`,
  `/api/generate`) and the upstream's token counts, like the other JSON routes. A request the
  client aborts cancels the upstream call; the row records what the gateway knows at that point,
  as on the other routes.
- **Capability `fim`:** a new verdict name (constant and doc comment next to `CapabilityRealtime`,
  the manual-only gate precedent). Writable by hand on the mapping (`capability_verdicts`;
  unknown/yes/no in the mapping form); `yes` is refused on a mapping whose effective kind is not
  one of the three (mirroring the reasoning kind check). Derived like `image_edit`: an `insert:
  yes` row from `ollama_api_show`, which the agent already reports for agent-launched Ollama
  children whose model supports FIM, satisfies `fim` unless a manual `fim: no` row opts the
  mapping out. No agent change. A direct (non-agent) Ollama application and llama.cpp have no
  probe signal (the gateway reads no `/api/show` capabilities, llama.cpp's `/props` has no FIM
  field), so they stay manual.
- **Listing:** `/v1/models` (both row sets) gains `capabilities.fim` (boolean), folded fail-closed
  over the name's offerable backends with the existing yes-fold used for embedding/rerank (every
  backend must satisfy `fim`; a vendor chat model of the same name makes it false). A local FIM
  model keeps `kind: "chat"` (it is also a chat model) and gains `completions` in `api`;
  `native_api` is unchanged. The LM Studio listing
  `/api/v1/models`, which shares the capabilities helper, does not get the key.
- **Where it lives (from the code map):** the handler mirrors `images_handler.go` (validation,
  preflight with `requiredCapabilities: [fim]`, routing-failure rows, `proxyNative` relay with
  `reselect`) and `decisions_handler.go` (a rebuilt `upstreamBody` per kind, the answer translated
  back). The coarse flavor stays `openai`, so no application needs a new flavor opt-in; the
  capability gate alone narrows the candidates, and requests with a required capability are
  kept off vendor accounts except for the Copilot case added below. `upstreamPath` gets a completions branch keyed on
  `Target.EffectiveKind()` (it also labels the usage row). The body/answer translators go to
  `internal/compat` (imports `internal/inference` only; no new archtest edge). The usage scanner's
  three per-flavor switches get the two upstream shapes (llama.cpp `tokens_evaluated` /
  `tokens_predicted`, Ollama `prompt_eval_count` / `eval_count`), else the row records 0 tokens.
  `OllamaClient` gets the `ProxyNative` it lacks today. Agent-launched children need no agent
  change: the agent router forwards unlisted paths (`/infill`, `/api/generate`) to the child.
  The body is capped (same default as `/v1/decisions`, 32 MiB). Whether llama-swap proxies
  `/infill` is unverified; the builder checks llama-swap's source and drops `llama_swap` from the
  kinds if it does not.

### Gateway: GitHub Copilot completion models (path C)

- **Token exchange:** also read `endpoints.proxy` and keep it with the bearer (`TokenSet`, next to
  `APIHost`), validated as strictly as the API host: https, no userinfo/port/path/query/fragment,
  host `proxy.githubcopilot.com`, `proxy.<label>.githubcopilot.com` or
  `copilot-proxy.githubusercontent.com`; an unacceptable proxy host disables completions for the
  account (no bearer leaves), it does not fail chat. Absent: `https://proxy.individual.githubcopilot.com`
  is NOT assumed; completions are unavailable until a token names a proxy.
- **Discovery:** `parseCopilotModels` also keeps `capabilities.type: "completion"` models whose
  policy is enabled (they list no `supported_endpoints` of their own; the servable endpoint is the
  engines completions path). They become vendor rows with the capability `fim` and kind
  `completion`.
- **Routing:** a `[fim]` request is eligible on a Copilot vendor account for such a model
  (`vendorCapabilitiesEligible` gains the case, like Copilot images); vendor-first/fallback modes
  apply as for chat. Other vendors stay excluded.
- **Dispatch:** `POST <proxy>/v1/engines/<model>/completions` with the account's Copilot bearer,
  the static Copilot headers and `Openai-Intent: copilot-ghost`; body `prompt`, `suffix`,
  `max_tokens`, `temperature`, `top_p`, `n: 1`, `stop`, and `stream` as the proxy requires (if it
  only streams, the gateway collects the SSE into the one JSON answer). Usage from the answer's
  `usage` when present; otherwise the row records the call with the counts the gateway can derive
  (the builder verifies live what the proxy returns). The existing 401/403/429 handling of the
  Copilot vendor applies.
- **Listing:** completion-kind rows appear only in `/v1/models?flavors=all` (the listing the
  Copilot clients and the extension read), with `kind: "completion"`, `api: ["completions"]`,
  `capabilities.fim: true`; the default listing (opencode, Codex catalog) is unchanged. Every row
  with `capabilities.fim` gets `completions` in `api`; `native_api` is unchanged. Chat readers
  (gateway-connect's `copilotcat`, BYOK, the extension's chat provider) skip non-chat kinds already.
- **REVERSE-ENGINEERED / VERIFY-LIVE**, like the other Copilot paths: the live check runs against a
  local gateway with the owner's Copilot account connected by device login.

### Extension: inline completion provider

- **Settings** (`opAiGateway.completions.*`):
  - `model` (string, default `""` = off): the gateway model id for ghost text.
  - `enable` (object, default `{"*": true, "plaintext": false, "markdown": false, "scminput": false}`):
    per-language switch, same shape as Copilot's.
- **Choosing the model:** command "OP AI Gateway: Select completion model" (quick pick: "Off",
  then FIM models (local FIM rows and Copilot completion rows, `kind: "completion"`), marked as
  such, then the chat models). The extension keeps completion-kind rows for this pick only; its
  chat provider still lists chat rows only and a status bar item showing the
  current completion model (or off) that opens the pick. The pick writes the user setting.
- **Path by model:** `capabilities.fim` true → FIM over `/v1/completions`; else the chat path on
  the model's wire (`pickWire`). A model that vanished from the list → no completions and a
  status bar warning, no notification.
- **Trigger and cancellation:** the provider waits 250 ms (debounce) after each call and returns
  nothing if cancelled meanwhile; an in-flight fetch is aborted on cancellation; at most one
  request in flight. Explicit triggers (`Alt+\`) skip the debounce. A small cache answers a
  position whose prefix extends the last request's prefix by text that matches the start of the
  last completion ("typing through") without a new request.
- **Context:** prefix up to ~6000 characters before the cursor and suffix up to ~2000 after,
  both cut at line boundaries and capped by the model's `context_length`; the relative file path
  and language id go into the chat prompt (FIM gets the raw prefix/suffix).
- **Single vs multi-line:** cursor after non-blank text on its line → single line (stop at
  `\n`); on a blank line → up to `max_tokens` (128 for FIM, 256 for chat), stopping at a blank
  line (`\n\n`).
- **Chat path specifics:** a fixed system prompt ("you are a code completion engine; return only
  the text to insert at the cursor marker, no fences, no explanation"), one user message with
  path, language, prefix, a cursor marker and suffix; no tools; streaming collected into one
  string; thinking parts ignored; the effort is the model's lowest level (`off` when offered).
  Code fences and a repeated prefix line are stripped.
- **Post-processing (both paths):** drop an empty result; trim trailing whitespace; cut the part
  that duplicates the text right after the cursor (the rest of the line or the suffix's next
  line).
- **Errors:** 401 → the existing sign-in offer; any other failure → output channel line and a
  status bar warning, at most once per minute per message; `404 routing.model_not_capable` on
  the FIM path → status bar says the model is not (or no longer) FIM-capable.
- **Copilot guard (builder-check call):** the extension writes no Copilot setting; gateway-connect
  owns those keys and their restore record, so two writers never disagree. The existing
  direct-Copilot guard (it fires while a `copilot`-vendor model is selectable, i.e. while signed in
  to GitHub) adds a line to its warning when `github.copilot.enable` or NES is still on, pointing
  at `gateway-connect vscode update`. Signed out, Copilot sends nothing (finding 2), so no warning.

### gateway-connect

- Both VS Code modes add two managed settings keys with recorded previous values:
  `github.copilot.enable` → `{"*": false}` (the whole object, so a language entry cannot turn it
  back on) and `github.copilot.nextEditSuggestions.enabled` → `false`. `off` restores them like the
  other four keys; a mode switch keeps them.
- `status` warns (German) while either key differs from the gateway value.
- **Existing installations (builder-check call):** `update` (both modes, also while the
  extension makes the model list a no-op) and `on` take over the two keys when the state does not
  record them yet, recording the values they replace. So users who set up before this change get
  Copilot's completions switched off by one `gateway-connect vscode update`.
- **Usage (builder-check call):** ghost text needs no separate usage reporting. FIM calls are
  recognisable by their `provider_path`; chat-path ghost text looks like any chat call of the
  token. A client/purpose column would be its own gateway change.
- The setup choice lists the Extension mode first and names ghost text in its label; BYOK's label
  says chat only. Setup in Extension mode prints how to pick the completion model; BYOK setup says
  ghost text needs the Extension mode and that Copilot's completions are switched off.
- User-facing text stays German, as in the rest of gateway-connect.

### Docs and ADR

A new ADR (next free number) records the decision, the rejected approaches and the findings;
ADR-147 gets an "Amended by" line. API surface, Compatibility & Inference (new subsection next to
§9.7), Building Block View §5.6, the gateway-connect README and the extension README follow.

## Live check (owner approved)

A gateway built from this branch runs locally (SQLite, `make run-gateway`, no Docker) with an
Ollama application on the local Ollama and `qwen2.5-coder:1.5b` pulled for the check (FIM via
`/api/generate` + `suffix`, and the chat path on the same model), and the owner's Copilot account
connected by device login (path C). Ghost text must appear in the isolated VS Code with the
extension installed from the branch build, and the requests must show in the gateway's usage.
llama.cpp `/infill` is covered by stub tests only. Copilot staying silent while signed in with the
two settings off is read from the bundle; the ADR says so.

## Left to the builder

- Exact debounce/prefix/suffix/max_tokens numbers within the ranges above.
- Package/file layout in the gateway and the extension, following the code around it.
- Whether the Ollama probe fits the existing probe code cheaply; if not, Ollama stays manual
  like llama.cpp, and the plan says so.
- Wording of English UI strings in the extension (the existing ones are mixed; match the nearest).
