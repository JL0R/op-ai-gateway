# Portal Chat Ghost Text Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Prompt suggestions (ghost text, Tab to accept) in the portal chat composer, served by a loaded local model through a new non-committing portal endpoint.

**Architecture:** A new resolve mode (`inference.Request.LoadedOnly`) lets a request reach only an instance that already has the model loaded, without parking or signalling demand. `POST /api/portal/chat-suggest` builds a FIM or chat request in process, runs it through the existing preflight and relays (`relayCompletions` / `complete`) into a buffering writer, cleans the answer and returns `{"suggestion"}`. The frontend adds a third picker, a suggestion hook (debounce, abort, typing-through) and an overlay text field.

**Tech Stack:** Go 1.26 (gateway backend), React + MUI + TypeScript, vitest.

**Spec:** `docs/superpowers/specs/2026-12-23-portal-chat-ghost-text-design.md` (approved). Read it before any task.

## Global Constraints

- All paths below are relative to the repo root; backend = `gateway/backend`, frontend = `gateway/frontend`.
- Repo text (code, comments, commits) in English. No `Co-Authored-By` / Claude trailers in commits.
- Commit messages: Conventional Commits (`feat(gateway): …`, `feat(portal): …`, `feat(routing): …`, `docs: …`) with a substantive body.
- Suggestion body cap: 64 KiB (`chatSuggestMaxBytes int64 = 64 << 10`).
- History: at most the last 6 entries, each at most 1 000 characters (client and server both enforce).
- FIM leg: `max_tokens 48`, `temperature 0.2`, `stop ["\n"]`, non-streaming.
- Chat leg: `max_tokens 64`, `temperature 0.2`, lowest reasoning effort the model offers, non-streaming.
- Prompt caps: prefix ≤ 6 000 chars, suffix ≤ 2 000 chars; with a known `context_size`, total prompt ≤ (`context_size` − output budget) × 3 chars.
- Server ceiling per suggestion: 15 s.
- Client: 300 ms debounce, one request in flight, error hint at most once per 60 s per message.
- New API codes: `suggest.model_required` (400), `suggest.prefix_required` (400), `portal.chat_suggest_unavailable` (400), `portal.chat_suggest_not_ready` (409); routing error `routing.no_loaded_instance` (409).
- Eligible suggestion model (picker and gate, one predicate): listing row with `local && !is_group && (role == "chat" || fim)`; the picker additionally excludes alias rows (`original_model_id` set and != `id`) because the gate refuses a request the preflight moves to another model (ruling R6).
- Client never aborts an in-flight suggestion on a keystroke: it lets it settle, discards a stale answer, and starts the next request only after the in-flight one settles; at most one in flight; abort only on unmount (ruling R5 — every client abort is logged as an error and recorded as an `error` usage row by the cores).
- A suggest 401/403 may be an upstream credential error relayed on the FIM leg: the suggestion client must not treat it as an expired session; it shows the throttled error hint.
- Go lint: CI runs `golangci-lint fmt --diff` and `golangci-lint run` per module (gofumpt, gocritic). Frontend CI runs `npm run format:check` (prettier) in addition to test/build/lint.
- The frontend TS lib predates ES2023: no `findLast`, `toSorted` etc.
- Next ADR number: ADR-180 (re-check `docs/architecture/09-architecture-decisions.md` before finalizing; serial PRs collide).

## Review Focus

1. **Draft with the cursor mid-text** (user moved the caret back into a sentence): a suggestion must not duplicate the text after the cursor, and Tab inserts at the caret, not at the end. → Task 3 `TestCleanSuggestionCutsSuffixTail`, Task 7 `inserts at the caret, not at the end`.
2. **Long prompt that wraps and scrolls** in the composer: the ghost text must stay aligned with the caret line after the textarea scrolls. → Task 7 `keeps the overlay scrolled with the textarea`.
3. **Thread switch or run-as token switch while a request is in flight**: a late answer must not show up in the other thread / under the other token. → Task 6 `drops an answer that arrives after the context changed`.
4. **Model unloaded while the user types** (agent evicts it): `409` must silence requests until the listing says loaded again, not retry on every pause. → Task 6 `stops asking after not_ready until the model is loaded again`.
5. **Chat model answers the draft instead of continuing it** ("Sure! Here is…"): the server must return the continuation or nothing, never a reply. → Task 3 `TestCleanSuggestionDropsAssistantPreamble`, Task 3 `TestChatSuggestBodyFramesDraftAsContinuation`.

---

## Phase 1 — Backend foundations

### Task 1: `LoadedOnly` resolve mode

**Files:**
- Modify: `gateway/backend/internal/inference/types.go` (next to `NoPark`/`CheckOnly`, ~:413-428)
- Modify: `gateway/backend/internal/routing/resolver.go` (`resolveStandard` :990 loop after `expandInstances` ~:1151; `resolveServerOverride` :1810; `resolveGroup` :3899; `neverParks` :2896; `signalOverflow` :2908; error vars ~:25-60)
- Modify: `gateway/backend/internal/gateway/inference_complete.go` (`completionErrorResponse`, `completionHTTPStatus`)
- Test: `gateway/backend/internal/routing/resolver_loaded_only_test.go` (new)

**Interfaces:**
- Produces: `inference.Request.LoadedOnly bool \`json:"-"\``; `routing.ErrNoLoadedInstance = errors.New("routing.no_loaded_instance")`; `completionHTTPStatus(ErrNoLoadedInstance) == 409`.

- [ ] **Step 1: Write the failing tests** in `resolver_loaded_only_test.go`, reusing the resolver test fixtures of the package (two candidates of one model; a fake `LoadedModelChecker`; a recording demand sink):
  - `TestLoadedOnlyPicksTheLoadedInstance`: A not loaded, B loaded → target is B.
  - `TestLoadedOnlyRefusesWhenNoneLoaded`: none loaded → `errors.Is(err, ErrNoLoadedInstance)`, demand sink saw no signal.
  - `TestLoadedOnlyTreatsUnknownAsNotLoaded`: nil checker (resolver without `SetLoadedModelChecker`) → `ErrNoLoadedInstance`.
  - `TestLoadedOnlyNeverParks`: the only loaded candidate is at its cap, queue configured → returns without waiting (served from the capped pool like `CheckOnly`), demand sink saw no signal.
  - `TestLoadedOnlySkipsVendorAccounts`: a vendor row of the same name exists → target has `VendorAccountID == ""` or `ErrNoLoadedInstance`, never the vendor.
  - `TestLoadedOnlyServerOverrideHonoursLoaded`: request with a server override to a server where the model is not loaded → `ErrNoLoadedInstance`.
  - `TestLoadedOnlyRefusesGroups`: the model name is a group → `ErrModelNotCapable`.
- [ ] **Step 2: Run** `cd gateway/backend && go test ./internal/routing/ -run LoadedOnly` → FAIL (undefined field/error).
- [ ] **Step 3: Implement.** Add the field with a doc comment in the style of its neighbours. In `Resolve`, treat `LoadedOnly` as `SkipVendorAccounts`. In `resolveStandard` (and the candidate set of `resolveServerOverride`) filter `turn` with a strict check: nil `r.loaded` → excluded; otherwise `modelLoadedOn(r.loaded, c)`. An empty filtered set → `ErrNoLoadedInstance`. `neverParks` returns true for `LoadedOnly`; `signalOverflow` returns early for it (as `CheckOnly`). `resolveGroup` with `LoadedOnly` → `ErrModelNotCapable`. In `inference_complete.go` map the error to 409 and the message "the model is not loaded on any instance".
- [ ] **Step 4: Run** `go test ./internal/routing/ ./internal/gateway/ -run 'LoadedOnly|Completion'` → PASS; then `go test ./internal/routing/` → PASS.
- [ ] **Step 5: Commit** `feat(routing): a loaded-only resolve mode that never parks or signals demand`.

### Task 2: `local` flag on the portal model listing

**Files:**
- Modify: `gateway/backend/internal/portal/service.go` (`ModelDTO` :1834ff; the fold near `fimOn` :4131-4138 and the DTO fill ~:4174)
- Test: `gateway/backend/internal/portal/service_models_local_test.go` (new; model on `service_models_vision_test.go`)

**Interfaces:**
- Produces: `ModelDTO.Local bool \`json:"local"\`` — true only when every offering of the name is a gateway mapping and the name is not a key of `vendorListing.flavors`; false for groups.

- [ ] **Step 1: Write the failing tests:** `TestModelsLocalTrueForGatewayMappings`, `TestModelsLocalFalseWhenVendorSharesName`, `TestModelsLocalFalseForGroups`, `TestModelsLocalFalseForVendorOnlyModel`.
- [ ] **Step 2: Run** `go test ./internal/portal/ -run ModelsLocal` → FAIL.
- [ ] **Step 3: Implement** a `localOn map[string]bool` folded like `fimOn` (AND over offerings, cleared by `vendor` names), set on the DTO; doc comment says it is the chat-suggest eligibility input and fail-closed.
- [ ] **Step 4: Run** `go test ./internal/portal/` → PASS.
- [ ] **Step 5: Commit** `feat(portal): mark gateway-served models as local in the model listing`.

## Phase 2 — Suggestion endpoint

### Task 3: Prompt building, trimming and answer cleaning (pure)

**Files:**
- Create: `gateway/backend/internal/gateway/chat_suggest_prompt.go`
- Create: `gateway/backend/internal/gateway/chat_suggest_clean.go`
- Test: `gateway/backend/internal/gateway/chat_suggest_prompt_test.go`, `chat_suggest_clean_test.go`

**Interfaces:**
- Produces:
  ```go
  type chatSuggestTurn struct { Role string `json:"role"`; Text string `json:"text"` } // role "user" | "assistant"
  type chatSuggestInput struct {
      Model   string            `json:"model"`
      Prefix  *string           `json:"prefix"`
      Suffix  string            `json:"suffix"`
      History []chatSuggestTurn `json:"history"`
  }
  // trimmed draft + history fitted to the model's window
  type chatSuggestDraft struct { Prefix, Suffix string; History []chatSuggestTurn }
  func fitChatSuggestDraft(in chatSuggestInput, contextSize, maxTokens int) chatSuggestDraft
  func chatSuggestFIMBody(model string, d chatSuggestDraft) []byte   // /v1/completions JSON
  func chatSuggestChatBody(model string, d chatSuggestDraft, effort string) []byte // /v1/chat/completions JSON
  func lowestSuggestEffort(levels []string) string // "" when none
  func cleanSuggestion(raw string, d chatSuggestDraft, chat bool) string // "" when nothing useful
  ```
- Constants: `chatSuggestHistoryMax = 6`, `chatSuggestTurnMaxChars = 1000`, `chatSuggestPrefixMaxChars = 6000`, `chatSuggestSuffixMaxChars = 2000`, `chatSuggestCharsPerToken = 3`, `chatSuggestFIMMaxTokens = 48`, `chatSuggestChatMaxTokens = 64`.

- [ ] **Step 1: Write the failing tests.**
  - `TestFitChatSuggestDraftKeepsLastSixTurns` (8 in → last 6, oldest first), `…CutsEachTurnTo1000Chars`, `…CutsPrefixFromItsStart` (keeps the 6 000 chars before the cursor), `…CutsSuffixFromItsEnd` (2 000), `…DropsHistoryBeforePrefix` (small `contextSize`: history emptied first, then prefix cut), `…UnknownContextSize` (0 → only the fixed caps).
  - `TestChatSuggestFIMBody`: JSON has `model`, `prompt` = rendered history (`"User: …\n\nAssistant: …\n\n"`) + `"User: "` + prefix, `suffix`, `max_tokens 48`, `temperature 0.2`, `stop ["\n"]`, `stream false`.
  - `TestChatSuggestChatBodyFramesDraftAsContinuation`: `messages` = `[system, user]`; system text is the fixed `chatSuggestSystemPrompt`; the user message contains the labelled history, then the draft as `prefix + "<|CURSOR|>" + suffix`, then an instruction to return only the continuation; `max_tokens 64`, `temperature 0.2`, `stream false`; `reasoning_effort` present only when `effort != ""`.
  - `TestLowestSuggestEffort`: `["high","low","medium"]` → `"low"`; `["none","low"]` → `"none"`; `nil` → `""` (order `off, none, minimal, low, medium, high, xhigh, max`, as `vscode-extension/src/completions/requests.ts`).
  - Cleaning, table tests mirroring `vscode-extension/test/completions/postprocess.test.ts` (single-line mode): `TestCleanSuggestionStripsFences`, `…CutsAtFirstNewline`, `…CutsSuffixTail` (suffix `" world"`, raw `"hello world"` → `"hello"`), `…DropsRestatedLineStart` (chat only), `…StripsWrappingQuotes` (`"\"and more\""` → `"and more"`), `…DropsAssistantPreamble` (chat raw `"Sure! Here is the rest: and more"` → `""`: a raw answer starting with a reply phrase — `Sure`, `Certainly`, `Here is`, `Hier ist`, `Gerne` — followed by `:` or `!` is discarded, not trimmed), `…EmptyWhenOnlyWhitespace`, `…KeepsLeadingSpace` (prefix `"I want"`, raw `" to go"` → `" to go"`).
- [ ] **Step 2: Run** `go test ./internal/gateway/ -run 'ChatSuggest|LowestSuggest|CleanSuggestion|FitChatSuggest'` → FAIL.
- [ ] **Step 3: Implement** in the two files. Bodies are `map[string]any` marshalled with `encoding/json`. `chatSuggestSystemPrompt` (exact copy): `You complete the user's draft of their next chat message. Return only the text that continues the draft at <|CURSOR|>: no quotes, no explanation, no text that already follows the cursor. Never answer or reply to the message.`
- [ ] **Step 4: Run** the same command → PASS.
- [ ] **Step 5: Commit** `feat(gateway): chat-suggest prompt building and answer cleaning`.

### Task 4: `POST /api/portal/chat-suggest`

**Files:**
- Create: `gateway/backend/internal/gateway/chat_suggest_endpoint.go`
- Modify: `gateway/backend/internal/gateway/server.go` (route next to `/api/portal/voice-chat-synth`, ~:2066)
- Test: `gateway/backend/internal/gateway/chat_suggest_endpoint_test.go`

**Interfaces:**
- Consumes: Task 1 `LoadedOnly`, `ErrNoLoadedInstance`; Task 2 `ModelDTO.Local`; Task 3 functions.
- Produces: route `POST /api/portal/chat-suggest` → `200 {"suggestion": string}`; refusals per Global Constraints.

- [ ] **Step 1: Write the failing tests.** Fixture: combine `newCompletionsTestServer`/`newCompletionsUpstream` (completions_handler_test.go:54-149, `fimYes()`) with `withLiveTicketSessions` + `seedLoginUser` + `loginCookie` as `newVoiceSynthWorld` does (voice_chat_synth_endpoint_test.go:97-161); a fake `LoadedModelChecker` on the resolver marks the model loaded; a chat-capable mapping for the chat leg with a mock upstream answering OpenAI chat JSON. Assert codes with `requireErrorCode`.
  - `TestChatSuggestFIMLeg`: fim:yes model, loaded → upstream got the FIM body (Task 3 shape), response `{"suggestion":"…"}` cleaned.
  - `TestChatSuggestChatLeg`: chat-only model → upstream got `/v1/chat/completions`-shaped body with the system prompt; cleaned suggestion returned.
  - `TestChatSuggestNotLoaded`: checker reports nothing → `409 portal.chat_suggest_not_ready`, upstream received no request.
  - `TestChatSuggestVendorModelUnavailable` / `…GroupUnavailable` / `…SpeechModelUnavailable` → `400 portal.chat_suggest_unavailable`, upstream untouched.
  - `TestChatSuggestValidation`: blank model → `400 suggest.model_required`; missing prefix → `400 suggest.prefix_required`; `"prefix": ""` → accepted; history not an array → `400 request.invalid_json`; body > 64 KiB → `413 request.body_too_large`.
  - `TestChatSuggestAuth`: cookie without `X-OP-CSRF` → `403 auth.csrf_required`; service token → 401; bearer `gateway:use` → 200.
  - `TestChatSuggestRunAs`: cookie + `X-OP-Run-As-Token` of the user's token → usage row attributed to that token; a foreign token id → refused by `runAsPrincipal`.
  - `TestChatSuggestNonCommitting`: after a 200, the chat store holds no new chat, run or turn.
  - `TestChatSuggestRecordsUsage`: one usage row for the principal per successful suggestion.
  - `TestChatSuggestUpstreamFailurePassesThrough`: upstream 500 → the core's status and code unchanged.
- [ ] **Step 2: Run** `go test ./internal/gateway/ -run ChatSuggest` → FAIL (404 route).
- [ ] **Step 3: Implement `func (s *Server) handlePortalChatSuggest(w http.ResponseWriter, r *http.Request)`**, in order: `requireMethod(POST)` → `requireWebScope(w, r, scopeGatewayUse)` → `runAsPrincipal` → `liftInferenceDeadlines` → read body under `chatSuggestMaxBytes` and validate → `context.WithTimeout(r.Context(), 15*time.Second)` → look up the row in `s.Portal.Models(ctx, token).Data` by `id`; not eligible (Global Constraints predicate) → `400 portal.chat_suggest_unavailable` (cause logged at Debug) → `fitChatSuggestDraft(in, row.ContextSize, maxTokens)` → build the body (FIM when `row.FIM`, else chat with `lowestSuggestEffort(row.Reasoning.Levels)`) → parse it (`compat.ParseCompletionsRequest` / `compat.ParseOpenAIChatCompletions`) → `inferencePreflight` with `completionsInferenceShape(model)` or the chat shape used by `handleOpenAIChat` (inference_handlers.go:47) → set `pf.Req.LoadedOnly = true` (merge with `pf.mergeInto` for chat) → relay into a `suggestBuffer` (a minimal buffering `http.ResponseWriter`: header map, status, bytes; no `Flusher`) via `relayCompletions` (FIM) or `complete` with a `render` closure that keeps `resp.Text` (chat) → on buffered status ≠ 200: if its error code is `routing.no_loaded_instance` write `409 portal.chat_suggest_not_ready`, else copy status, `Content-Type` and body through → on 200: take the text (FIM: `choices[0].text` of the buffered text_completion JSON; chat: the captured `resp.Text`) → `cleanSuggestion` → `writeJSON(w, 200, map[string]string{"suggestion": s})`. Doc comment in the style of `handlePortalVoiceChatSynth`: non-committing by construction, auth, order of checks, inherited billing.
- [ ] **Step 4: Run** `go test ./internal/gateway/ -run 'ChatSuggest|VoiceChatSynth|Completions'` → PASS; then `go test ./...` in `gateway/backend` → PASS (known flakes in MEMORY are not regressions); `golangci-lint fmt --diff && golangci-lint run` in `gateway/backend` → clean.
- [ ] **Step 5: Commit** `feat(gateway): POST /api/portal/chat-suggest for prompt suggestions`.

## Phase 3 — Frontend

### Task 5: API client, model fields, eligible models and stored choice

**Files:**
- Modify: `gateway/frontend/src/api/models.ts` (`ModelOption`: add `fim?: boolean; local?: boolean; role?: string;`)
- Create: `gateway/frontend/src/api/chatSuggest.ts`
- Create: `gateway/frontend/src/components/chat/suggest/suggestModels.ts`
- Test: `gateway/frontend/src/api/chatSuggest.test.ts`, `gateway/frontend/src/components/chat/suggest/suggestModels.test.ts`

**Interfaces:**
- Produces:
  ```ts
  export type ChatSuggestTurn = { role: 'user' | 'assistant'; text: string };
  export type ChatSuggestArgs = { model: string; prefix: string; suffix: string; history: ChatSuggestTurn[]; runAsTokenId?: string };
  export function chatSuggestApi(fetcher: Fetcher): { suggest(args: ChatSuggestArgs, signal: AbortSignal): Promise<string> };
  export function isSuggestEligible(m: ModelOption): boolean; // local && !is_group && (role === 'chat' || fim) && !(original_model_id && original_model_id !== id)
  export function suggestHistory(messages: ChatUiMessage[]): ChatSuggestTurn[]; // last 6 user/assistant text turns, each ≤ 1000 chars; tool turns and non-text parts skipped
  export const SUGGEST_MODEL_STORAGE_KEY = 'op-chat-suggest-model';
  export function readSuggestModel(): string; export function writeSuggestModel(id: string): void;
  ```
- [ ] **Step 1: Write the failing tests.** `chatSuggest.test.ts`: POSTs `/api/portal/chat-suggest` with `X-OP-CSRF`, JSON body `{model, prefix, suffix, history}`, sends `X-OP-Run-As-Token` only when `runAsTokenId` is set, resolves to the `suggestion` string, rejects with a `PortalApiError` carrying `portal.chat_suggest_not_ready` on 409; a 401 rejects with a `PortalApiError` and does not trigger the portal's session-expired handling. `suggestModels.test.ts`: eligibility truth table (vendor, group, speech-role, fim-only-local, chat-local, alias row); `suggestHistory` keeps last 6, cuts to 1000, skips `tool`, joins text parts of a parts array and ignores image/audio parts; storage round-trip and `''` when storage throws.
- [ ] **Step 2: Run** `cd gateway/frontend && npx vitest run src/api/chatSuggest.test.ts src/components/chat/suggest/suggestModels.test.ts` → FAIL.
- [ ] **Step 3: Implement** using `request<T>` from `api/transport.ts` (it sets CSRF and the signal).
- [ ] **Step 4: Run** the same → PASS.
- [ ] **Step 5: Commit** `feat(portal): chat-suggest API client and eligible suggestion models`.

### Task 6: `useGhostSuggestion` hook

**Files:**
- Create: `gateway/frontend/src/components/chat/suggest/useGhostSuggestion.ts`
- Test: `gateway/frontend/src/components/chat/suggest/useGhostSuggestion.test.tsx`

**Interfaces:**
- Consumes: Task 5 `chatSuggestApi`, `ChatSuggestTurn`.
- Produces:
  ```ts
  export type GhostState = { suggestion: string; status: 'idle' | 'not_ready' | 'error'; errorMessage?: string };
  export function useGhostSuggestion(opts: {
    enabled: boolean;              // model chosen, loaded per listing, text thread, not streaming
    model: string; runAsTokenId: string; contextKey: string; // contextKey = chat id + token id + model
    history: ChatSuggestTurn[];
    suggest: (args: ChatSuggestArgs, signal: AbortSignal) => Promise<string>;
    debounceMs?: number;           // default 300
    now?: () => number;
  }): GhostState & {
    onDraftChange(text: string, caret: number, hasSelection: boolean, composing: boolean): void;
    accept(): string;              // returns the suggestion and clears it
    dismiss(): void;
  };
  ```
- [ ] **Step 1: Write the failing tests** (fake timers): `asks after 300 ms of no typing`, `never aborts the in-flight request on a keystroke; discards its stale answer and asks again once it settled` (at most one request in flight; unmount aborts), `keeps the rest when the user types through the suggestion` (no new request), `clears on a non-matching keystroke and restarts the pause`, `asks nothing for whitespace-only drafts, during composition or with a selection`, `stops asking after not_ready until the model is loaded again` (status `not_ready`; re-enabled when `enabled` toggles false→true), `drops an answer that arrives after the context changed` (contextKey changes mid-flight → suggestion stays `''`), `reports an error at most once a minute per message`, `accept returns and clears; dismiss clears`.
- [ ] **Step 2: Run** `npx vitest run src/components/chat/suggest/useGhostSuggestion.test.tsx` → FAIL.
- [ ] **Step 3: Implement.** Request only when the caret is at a position with the current draft; the cache entry is `{contextKey, prefix, completion}` exactly as `CompletionEngine.fromCache` in `vscode-extension/src/completions/engine.ts`.
- [ ] **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat(portal): ghost suggestion hook with debounce, abort and typing-through`.

### Task 7: `GhostTextField` overlay

**Files:**
- Create: `gateway/frontend/src/components/chat/suggest/GhostTextField.tsx`
- Test: `gateway/frontend/src/components/chat/suggest/GhostTextField.test.tsx`

**Interfaces:**
- Produces: `export function GhostTextField(props: TextFieldProps & { suggestion: string; onAccept(): void; onDismiss(): void }): JSX.Element` — a drop-in for the composer's `TextField`; renders a non-interactive, `aria-hidden` mirror layer behind the textarea showing `value.slice(0, caret)` (transparent text) + the suggestion (muted, `var(--muted)` or the theme's `text.disabled`) and keeps its `scrollTop` equal to the textarea's.
- [ ] **Step 1: Write the failing tests:** `Tab with a suggestion calls onAccept and prevents default`, `Tab without a suggestion keeps the default` (event not prevented), `Escape calls onDismiss`, `Enter is passed to the caller's onKeyDown unchanged`, `inserts at the caret, not at the end` (render with caret mid-value; after accept the parent's value is `before + suggestion + after` — test via a small controlled harness), `keeps the overlay scrolled with the textarea` (fire `scroll` with `scrollTop = 40` → mirror `scrollTop === 40`), `the textarea value never contains the suggestion`, `mirror is aria-hidden`, `moving the caret or clicking calls onDismiss` (`select`/`click` events with a caret change).
- [ ] **Step 2: Run** `npx vitest run src/components/chat/suggest/GhostTextField.test.tsx` → FAIL.
- [ ] **Step 3: Implement.** Copy font, padding, line height, letter spacing and `white-space: pre-wrap; word-wrap: break-word` from the textarea's computed style on mount and resize; the mirror sits in the same `InputBase` root with `position: absolute; inset: 0; pointer-events: none`; the textarea background is transparent while a suggestion shows. Accepting computes the new value and caret and calls the field's `onChange` path so `c.setInput` stays the single writer.
- [ ] **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat(portal): ghost text overlay for the chat composer`.

### Task 8: Wire into `Chat.tsx` + i18n

**Files:**
- Modify: `gateway/frontend/src/components/Chat.tsx` (picker block :428-460; composer `TextField` ~:1308-1336)
- Modify: `gateway/frontend/src/i18n.ts` (German block near `chatModel` :229, English near :7027)
- Test: `gateway/frontend/src/components/Chat.suggest.test.tsx` (new; reuse the existing Chat test harness/mocks)

**Interfaces:**
- Consumes: Tasks 5–7.
- i18n keys (de / en): `chatSuggestModel` "Prompt-Vorschläge" / "Prompt suggestions"; `chatSuggestOff` "Aus" / "Off"; `chatSuggestFimMark` "FIM"; `chatSuggestNotLoaded` "Modell nicht geladen – keine Vorschläge" / "Model not loaded — no suggestions"; `chatSuggestModelGone` "Gewähltes Modell hier nicht verfügbar" / "The chosen model is not available here"; `chatSuggestError` "Vorschläge fehlgeschlagen: {message}" / "Suggestions failed: {message}".
- [ ] **Step 1: Write the failing tests:** `shows the suggestion picker only for text threads`, `lists only eligible models, FIM ones marked, not-loaded ones marked`, `persists the choice in localStorage`, `a stored model missing from the listing reads as off with the gone hint`, `typing shows ghost text from the endpoint and Tab accepts it`, `Enter sends only the typed text while a suggestion shows`, `sends the run-as token header when the thread runs as a token`.
- [ ] **Step 2: Run** `npx vitest run src/components/Chat.suggest.test.tsx` → FAIL.
- [ ] **Step 3: Implement.** A third `SearchableSelect id="chat-suggest-model"` under `chat-model`, only when `isTextThread`; options `[{value:'', label:t.chatSuggestOff}, ...c.modelOptions.filter(isSuggestEligible)]` with `loaded` as for the chat picker and `FIM` appended to the label for `fim`. Helper text from the hook state / gone check. Replace the composer `TextField` with `GhostTextField`, feeding `useGhostSuggestion` with `contextKey = chatId + '|' + c.selectedTokenId + '|' + model` and `suggestHistory(c.messages)`. Do not send the thread's server override.
- [ ] **Step 4: Run** `npx vitest run src/components/Chat` → PASS; then `npm run test`, `npm run build`, `npm run lint`, `npm run format:check` → all clean.
- [ ] **Step 5: Commit** `feat(portal): prompt suggestions in the chat composer`.

## Phase 4 — Documentation and finish

### Task 9: Architecture docs

**Files:**
- Modify: `docs/architecture/09-architecture-decisions.md` (new ADR-180 at the end; add an "Amended by ADR-180" note under ADR-149)
- Modify: `docs/architecture/reference/api-surface.md` (route row after `/api/portal/voice-chat-synth` :388; error codes table ~:602)
- Modify: `docs/architecture/05-building-block-view.md`, `docs/architecture/06-runtime-view.md` (the portal-door and resolver sections), `docs/architecture/cross-cutting/routing-and-model-selection.md` (the `LoadedOnly` mode next to `NoPark`/`CheckOnly`)

- [ ] **Step 1: Write ADR-180** "Portal prompt suggestions: a non-committing portal door with a loaded-only, never-parking resolve; local models only" — context (ADR-149, bearer-only `/v1/completions`), decision (spec Design section), the three approaches with the choice, consequences (no cold starts; unknown loaded state = not loaded; suggestions count against limits).
- [ ] **Step 2: Update** api-surface (route row in the style of the voice-chat-synth row; the five codes), building-block/runtime/routing docs.
- [ ] **Step 3: Verify** links: `grep -n "adr-180" docs/architecture -r` resolves to the heading slug.
- [ ] **Step 4: Commit** `docs: ADR-180 portal prompt suggestions`.

### Final verification (whole branch)

- [ ] `cd gateway/backend && go test ./... && golangci-lint fmt --diff && golangci-lint run`
- [ ] `cd gateway/frontend && npm run test && npm run build && npm run lint && npm run format:check`
- [ ] Sonar per repo flow (`make sonar-gate` + branch-findings, judged on new code).
- [ ] Manual check in the running portal with a loaded local model (and once with it unloaded → no load triggered on the agent).
- [ ] Manual check: chat model and suggestion model on one Ollama/llama-swap app without an agent, send then type immediately → the chat model stays loaded.
- [ ] Before the PR: fold durable content into `docs/architecture/` (Task 9), delete `docs/superpowers/`, check `git diff --name-only main...HEAD` shows neither path.
