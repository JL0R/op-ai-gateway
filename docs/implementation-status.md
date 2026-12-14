# Implementation status — feat/vscode-inline-completions (branch-local, removed before the PR)

Spec: docs/superpowers/specs/2026-12-14-vscode-ghost-text-design.md (approved 2026-12-14)
Plan: docs/superpowers/plans/2026-12-14-vscode-ghost-text.md

- [ ] Task 1 ADR-149
- [x] Task 2 fim verdict
- [x] Task 3 listing + mapping form
- [x] Task 4 /v1/completions (llama.cpp, llama-swap, Ollama)
- [ ] Task 5 Copilot completion models
- [ ] Task 6 extension model list
- [ ] Task 7 completion engine
- [ ] Task 8 inline provider, picker, guard, 0.4.0
- [ ] Task 9 gateway-connect Copilot settings, 0.4.0
- [ ] Task 9b supported-program lists (portal + READMEs)
- [ ] Task 10 reference docs
- [ ] Task 11 verification + live check
- [ ] Task 12 cleanup + PR

Next: Task 5 (Copilot completion models: extend `completionsWireFor` in
internal/gateway/completions_handler.go with the Copilot vendor case). Task 1
(ADR-149) is still open in this list.

Task 4 notes: llama-swap proxies `POST /infill` (verified in its source,
`modelPostJSONRoutes` in internal/server/server.go, and its README), so
`llama_swap` stays in `routing.FIMKinds`; ADR-149's sentence now states that.
`OllamaClient.ProxyNative` serves `/api/generate` only; every other native path
(an Ollama application's `/v1/responses` / `/v1/messages` passthrough) keeps the
502 `provider.unavailable` it had before this branch (controller ruling, pinned by
`TestOllamaResponsesPassthroughStillRefused`).
