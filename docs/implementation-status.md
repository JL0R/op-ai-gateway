# Implementation status — feat/vscode-inline-completions (branch-local, removed before the PR)

Spec: docs/superpowers/specs/2026-12-14-vscode-ghost-text-design.md (approved 2026-12-14)
Plan: docs/superpowers/plans/2026-12-14-vscode-ghost-text.md

- [ ] Task 1 ADR-149
- [x] Task 2 fim verdict
- [x] Task 3 listing + mapping form
- [x] Task 4 /v1/completions (llama.cpp, llama-swap, Ollama)
- [x] Task 5 Copilot completion models
- [x] Task 6 extension model list
- [x] Task 7 completion engine
- [x] Task 8 inline provider, picker, guard, 0.4.0
- [x] Task 9 gateway-connect Copilot settings, 0.4.0
- [x] Task 9b supported-program lists (portal + READMEs)
- [x] Task 10 reference docs
- [ ] Task 11 verification + live check
- [ ] Task 12 cleanup + PR

Next: Task 11 (verification + live check). Task 10 done (compat §3.12 + the §3 endpoints row, §9.7, §10, §13; api-surface, openapi, data-model `fim`, building blocks §5.5/§5.6, risks, external-vendor-accounts §4 exceptions list and §4.8, ADR-149 links, READMEs). Task 9b done (portal `connectIntro` de/en and the root README and gateway-connect README name the Copilot CLI, VS Code with ghost text, and the Copilot app; the gateway-connect prerequisites list them too; ConnectAppsSection test `shows the supported programs`). Task 9 done (gateway-connect manages github.copilot.enable and github.copilot.nextEditSuggestions.enabled in both VS Code modes; update/on take them over for older states; Extension update takes them over too; status warns; Extension listed first in setup choices). Task 8 done (inline provider, picker, status item, guard hint, 0.4.0 in both places). Task 7 done (engine in `vscode-extension/src/completions/`, `WIRES` moved to `src/wires/index.ts`). Task 6 done (`GatewayModel.kind`/`fim`; `completion`
rows kept from `/v1/models?flavors=all`, chat provider lists chat rows only). Task 1 (ADR-149) is still open in this list.

Task 5 notes: Copilot completion models (`capabilities.type: "completion"`) are
stored with the marker endpoint `/v1/completions`; a `[fim]` request reaches only a
Copilot completion row (`routing.IsVendorCompletionModel`, target mark
`CopilotCompletions`) and is sent to the account's validated proxy host
(`TokenSet.ProxyHost`, `vendorauth.ValidCopilotProxyHost`) at
`/v1/engines/{model}/completions` with `Openai-Intent: copilot-ghost`. A set without a
proxy host is re-exchanged once per completions dispatch, held by a separate backoff
key when the exchange still names none; chat is unaffected. The listing carries the
rows only in `?flavors=all` (`ModelsResponse.Completions`, not serialized by the
portal). `BuildCopilotCompletionsBody` sends `stream: false`
(`copilotCompletionsStream`); Task 11's live check decides whether to flip it, the
translator already reads SSE. R5: every FIM upstream gets `max_tokens` 16 when the
client sends none (`compat.CompletionsDefaultMaxTokens`).

Task 4 notes: llama-swap proxies `POST /infill` (verified in its source,
`modelPostJSONRoutes` in internal/server/server.go, and its README), so
`llama_swap` stays in `routing.FIMKinds`; ADR-149's sentence now states that.
`OllamaClient.ProxyNative` serves `/api/generate` only; every other native path
(an Ollama application's `/v1/responses` / `/v1/messages` passthrough) keeps the
502 `provider.unavailable` it had before this branch (controller ruling, pinned by
`TestOllamaResponsesPassthroughStillRefused`).
