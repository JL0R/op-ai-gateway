# Copilot clients — spike results (2026-12-14)

Branch-local working notes for plan `docs/superpowers/plans/2026-12-14-copilot-clients.md`.

## Task 1 — Copilot CLI 1.0.125 (installed via npm) and Copilot app

Method: isolated `COPILOT_HOME`, `COPILOT_OFFLINE=true`, no GitHub token in the environment, a recording
stub on the Mac's LAN address (not loopback) answering streamed text and one `view` tool call per wire.

1. **Persistent offline setting: none.** `copilot help config` lists no offline key; only the
   `COPILOT_OFFLINE` env var exists. → Task 7 offers `wrapper` and `warn` only (no `setting` value).
2. **Offline mode accepts a non-loopback provider.** Requests reached the stub at a LAN address with
   `COPILOT_OFFLINE=true`; GitHub auth, telemetry and auto-update were skipped ("Running in offline mode").
3. **Model reference is `<provider>/<model id>`** (`--model gw-chat/local-qwen`, and in `/model`).
   A bare id that is not unique fails with "Provider model '…' is not registered". Ids containing `/`
   work (`gw-messages/gh/claude-sonnet-5.5`).
4. **Paths appended to `baseUrl`:**
   - `type: anthropic` → `<baseUrl>/v1/messages` (so `baseUrl` = the gateway Claude root, as for Claude Code).
   - `type: openai`, `wireApi: responses` → `<baseUrl>/responses` (so `baseUrl` = `<root>/v1`).
   - `type: openai`, `wireApi: completions` → `<baseUrl>/chat/completions` (`baseUrl` = `<root>/v1`).
5. **Auth:** `bearerToken` → `Authorization: Bearer …` on all three (anthropic sends no `x-api-key` when
   only `bearerToken` is set). Extra headers: `anthropic-version: 2023-06-01`, `x-initiator`,
   `x-interaction-type`, `user-agent: copilot-agent-runtime/1.0.125`.
6. **Bodies:** Messages: `max_tokens 8192`, `temperature 0`, `system`, `tools`, no `thinking` for an
   unknown model id. Responses: `store: false`, `include: ["reasoning.encrypted_content"]`,
   `reasoning {effort: medium, summary: auto}`, `text {verbosity: low}`, `prompt_cache_key`,
   `parallel_tool_calls`. Chat: `stream_options`, `tools`. ~19 tools (`bash`, `view`, `edit`, …), ~60 KB.
7. **Tool round-trip completed on all three wires** (tool result sent back, final text shown).
   On Messages the CLI reported "Response was interrupted due to a server error. Retrying..." twice
   against the stub although the stub recorded only two requests; most likely a stub SSE detail — the
   Task 5 conformance test against the real gateway settles it.
8. **Unknown model ids** trigger a token-multiplier warning and default capabilities; the model entry's
   `modelId` (well-known base id) fixes that. Ruling for Task 6: `modelId` is not set — the gateway
   listing carries no well-known base id and the warning is cosmetic.
9. Fixtures: `gateway/backend/internal/gateway/testdata/copilot_cli/{messages,responses,chat_completions}_request.json`
   (the tool-result turn of each wire; token and LAN address absent).

**Copilot app:** not installed on this machine; step skipped. → Task 15 uses the print-and-verify
branch (no file writing).

## Task 2 — VS Code 1.150 (Copilot Chat 0.78.0 built in)

Method: isolated profile (`--user-data-dir`, never signed in to GitHub), throwaway extension registering
vendor `op-ai-gateway-spike` with one model, a Custom Endpoint group pointed at the recording stub,
`chat.agentHost.byokModels.enabled: true`, `chat.byokUtilityModelDefault: mainAgent`. The owner clicked.

1. **Extension models work in the Copilot harness without GitHub sign-in.** The request carried the
   Copilot-CLI tool set (`bash`, `view`, `edit`, session tools, 63 tools); the agent host log says
   "Wired 1 BYOK model(s) … via loopback proxy". So the harness spike passes; no Local-only fallback.
2. **Utility requests go to the selected model** with `chat.byokUtilityModelDefault: mainAgent` (a
   2-turn, tool-less, `max_tokens 32` request arrived at the extension). Setting values: enum
   `none | mainAgent | copilot` (default `copilot`). `chat.utilityModel` / `chat.utilitySmallModel`
   store `<vendor>/<model id>` and exclude vendor `copilot`.
3. **Signed out, `vscode.lm.selectChatModels({vendor: 'copilot'})` returns 0 models**; all models are
   `op-ai-gateway-spike/spike-echo`, `customendpoint/spike-chat`, … → the extension's guard can use it.
4. **Custom Endpoint (BYOK) works signed out**, but the built-in Copilot Chat extension activates only
   when the model picker is opened (`onLanguageModelChatProvider:copilot`); its models are
   `customendpoint/<id>`; it sends `user-agent: GitHubCopilotChat/0.78.0`.
5. **The BYOK key cannot be written by a third party.** VS Code resolves the group's `apiKey` only when
   it is `${input:chat.lm.secret.<random>}` pointing into VS Code's secret storage (core code: the
   `chat.lm.secret.` prefix); a plain-text key or any other `${input:…}` resolves to nothing and the
   request goes out with an empty `Authorization: Bearer`. `requestHeaders` cannot carry
   `authorization`. The key enters secret storage only through VS Code's own model-management UI.
