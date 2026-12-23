# Portal chat ghost text — design

Status: approved 2026-12-23. Branch `feat/portal-chat-ghost-text`.

## Intent

The VS Code extension already shows ghost text from a gateway model
(ADR-149: FIM over `/v1/completions`, or a chat prompt for a non-FIM model).
The portal chat gets the same idea for **writing prompts**: the user picks an
extra "suggestion model" (for example a small local model such as
`Qwen/Qwen2.5-1.5B-Instruct`), and while they type in the chat composer a
grey continuation appears after the cursor; **Tab** takes it over.

The why (user): mainly to **write longer prompts faster**. The last few
messages of the thread are useful context, so a suggestion can pick up names,
terms and the topic of the conversation.

## Goals

- A second model picker in the portal chat, "Prompt suggestions", with *Off*
  as default. It offers the **local** text chat models (served by the
  gateway's own mappings, never a vendor account) the current principal can
  reach; FIM-capable ones are marked.
- While typing in a text thread's composer, after a short pause, a grey
  continuation of the draft appears at the cursor. Tab accepts it, Esc
  dismisses it, typing on through it keeps the rest.
- The suggestion is conditioned on the draft (text before and after the
  cursor) and on the last few text messages of the thread.
- One narrow backend endpoint builds the prompt, picks FIM or chat by the
  model's capability, cleans the answer and bills it like any other request.

## Non-goals

- Multi-line or paragraph-long suggestions (one line, up to the end of the
  line or a short token budget).
- Word-by-word acceptance (Ctrl/Alt+→) — possible later.
- Suggestions in the image, speech or transcription composers, in the system
  prompt field, or in Voice Chat.
- Touch devices without a Tab key (the feature works but has no accept
  gesture; no special mobile UI).
- Changing the VS Code extension or `/v1/completions`.

## Anti-goals (a failure even if it "works")

- Typing lags, the caret jumps, or the composer reflows when a suggestion
  appears or disappears.
- Enter sends the suggestion. Enter sends exactly what the user typed.
- Tab is swallowed when no suggestion is visible (keyboard users must still
  tab out of the composer).
- A suggestion request writes anything into the thread (no run, no turn, no
  blob) or changes what the chat itself sends.
- A browser session cookie becomes a general-purpose inference door: the
  endpoint must not let a caller run arbitrary chat requests through it.
- A suggestion loads, starts or evicts a model, or waits in the admission
  queue. On a GPU with room for one model, suggestions must never push the
  thread's chat model out (user decision).
- A typing pause becomes a paid or quota-counted vendor call (user
  decision: local models only).

## Constraints (found in the code)

- `/v1/completions` is bearer-only; a session cookie is refused
  (`gateway/backend/internal/gateway/completions_handler.go`). The portal
  therefore needs a door of its own, modelled on
  `POST /api/portal/voice-chat-synth` (`voice_chat_synth_endpoint.go`):
  `requireWebScope(gateway:use)`, `X-OP-CSRF` for a cookie, service tokens
  refused, non-committing by construction (the body names no chat).
- The portal model listing already carries `fim` and `context_size` on the
  wire (`portal.ModelDTO`, `service.go`); the frontend `ModelOption` type
  does not declare `fim` yet.
- The chat can run as a token (`X-OP-Run-As-Token`, `chat-run-as-token`
  picker). The listing and the chat's own requests follow that principal.
- The composer is an MUI multiline `TextField` (`Chat.tsx`, `#chat-message`);
  Enter sends, Shift+Enter is a newline, IME composition is respected. A
  textarea cannot render inline grey text itself.
- The VS Code engine (`vscode-extension/src/completions/`) has the client
  logic to mirror (debounce, one request in flight, typing-through cache,
  error throttling) and `postprocess.ts` the answer cleaning to port.

## Approaches considered

1. **Everything in the browser, like VS Code.** Port `engine.ts` to the
   portal and give the browser cookie doors onto `/v1/completions` and onto a
   non-committing chat call. Reuses the most code, but opens a general chat
   door for session cookies (larger attack surface than the feature needs)
   and splits prompt logic between TypeScript and Go.
2. **A dedicated suggestion endpoint in the backend — chosen.** One portal
   route, `POST /api/portal/chat-suggest`, takes the model, a short history
   and the draft around the cursor; the server picks FIM or chat, builds the
   prompt with a fixed system prompt and a small token budget, trims to the
   model's context window, cleans the answer and returns one suggestion. The
   frontend only debounces, caches, renders and handles keys. One narrow
   door, prompt logic in one place and testable in Go. Cost: the answer
   cleaning is ported to Go.
3. **FIM models only.** Simplest, but FIM models are trained on code and
   write prose poorly, and the user's example model is an instruct model.
   Dropped.

The user picked approach 2.

## Design

### Endpoint: `POST /api/portal/chat-suggest`

- **Auth** as `voice-chat-synth`: `requireWebScope(gateway:use)`, cookie
  needs `X-OP-CSRF`, bearer does not, service token `401`. Run-as goes
  through `runAsPrincipal` (`run_as.go`) as the `/v1` handlers do
  (`voice-chat-synth` itself does not handle it): the browser sends
  `X-OP-Run-As-Token` with the thread's selected token, as it already does
  for the model listing, so a suggestion runs as the principal the thread
  runs as. (The chat's own runs get run-as server-side from the stored
  thread settings; that path is not reused.)
- **Body** (cap 64 KiB, `413 request.body_too_large` past it):
  ```json
  {
    "model": "Qwen/Qwen2.5-1.5B-Instruct",
    "prefix": "text before the cursor",
    "suffix": "text after the cursor",
    "history": [{ "role": "user" | "assistant", "text": "..." }]
  }
  ```
  `history` is optional, oldest first; the server keeps at most the last 6
  entries and cuts each to 1 000 characters (the client sends no more than
  that either). Only text — no images, tool calls or attachments.
- **Validation** (new codes, API surface): blank model
  `400 suggest.model_required`; `prefix` missing or not a string
  `400 suggest.prefix_required` (an empty string is valid); wrong-typed
  `suffix`/`history` `400 request.invalid_json`.
- **Model gate.** The model must be reachable by the principal, be served
  by local mappings only (no vendor account among its offerings — a vendor
  model of the same name refuses it, as for `fim`), and be either
  FIM-capable (`routing.SatisfiesFIM`, the `/v1/completions` predicate) or a
  text chat model. Otherwise `400 portal.chat_suggest_unavailable`, cause
  only in the log. FIM wins when the model has both.
- **Loaded only, never waits (user decision).** A suggestion is served only
  by an instance that already has the model loaded. It never parks in the
  admission queue, never signals demand and never triggers a load, start or
  eviction. No loaded instance, or every loaded one at its cap →
  `409 portal.chat_suggest_not_ready` (no upstream call, nothing billed); the
  client shows nothing and the picker's helper says "model not loaded".
  `inference.Request.NoPark`/`CheckOnly` are the nearest existing flags but
  neither fits as-is (`NoPark` still signals demand, `CheckOnly` only
  checks, and both still pick a not-loaded candidate, which then
  cold-loads upstream on dispatch); a new resolve mode is added.
  Further calls made while planning:
  - **Unknown loaded state counts as not loaded.** An upstream the gateway
    has no loaded-model data for (no agent report, no stored
    `LoadedModelsPath`) gets no suggestions; this matches the listing,
    which shows such models as not loaded too.
  - **Model groups are not eligible** (picker and gate), and the thread's
    server override is not sent; a run-as token's own server override still
    applies and is held to the same loaded-only rule.
  - The `409` refusal is a routing failure, so it is recorded the way the
    cores record routing failures today (no upstream call, nothing billed).
- **FIM path.** The existing completions core (the relay behind
  `/v1/completions`, `completionsWireFor`) with
  `prompt = rendered history + prefix`, `suffix`, `max_tokens 48`,
  `temperature 0.2`, `stop ["\n"]`. History is rendered as plain text
  (`User: …` / `Assistant: …` blocks, then the draft), so the model sees the
  draft as the start of the next user message.
- **Chat path.** A non-streaming chat request on the model's own wire with
  a fixed system prompt along the lines of: *"You complete the user's draft
  of their next chat message. Return only the text to insert at <|CURSOR|>:
  no quotes, no explanation, never answer the message."* The history and
  the draft with the cursor marker go in **one user message**, clearly
  labelled, so the model does not reply to the conversation. `max_tokens 64`,
  lowest reasoning effort the model offers (as `lowestEffort` in the
  extension), temperature 0.2.
- **Trimming.** Prompt budget from `context_size` minus the output budget;
  history is dropped oldest-first before the prefix is cut, and the prefix is
  cut from its start.
- **Cleaning.** A Go port of `cleanCompletion` (fences, a restated line start
  for chat answers, single-line cut, a tail the suffix already has) plus
  stripping wrapping quotes. Nothing useful left → empty suggestion.
- **Answer.** `200 {"suggestion": "..."}` (possibly `""`). An upstream
  failure keeps the core's status and code. Billing is the cores' own,
  unchanged: one usage row per suggestion for the principal; no
  storage, no run, no chat turn. Capture follows the existing per-token rule.
  Suggestions count against the principal's rate and budget limits like any
  request (`admitPrincipal`); debounce and abort keep the volume low. Our
  call: no separate limit class.
- **Cancellation.** The client aborts a stale request; the request context
  cancels the upstream call. A server-side ceiling of 15 s.
- **Deadlines.** Lift the 30 s read/write deadlines as the cores do
  (`liftInferenceDeadlines`).

### Frontend

- **Picker.** A third `SearchableSelect`, `#chat-suggest-model`, under the
  chat model, label "Prompt suggestions" / "Prompt-Vorschläge": *Off*, then
  the eligible chat models from `/api/portal/models`, those with `fim: true`
  marked "FIM". The listing has no FIM-only rows (the only ones in the
  system are vendor Copilot completion models, kept out of `Data` on
  purpose: `ModelsResponse.Completions` in `portal/service.go`); they are not
  offered. Vendor-account models are not offered either (user decision):
  the listing has no vendor marker today, so a `local` flag (true only when
  every offering is a gateway mapping and no vendor model shares the name,
  fail-closed like `fim`) is added to `portal.ModelDTO` and `ModelOption`,
  and the gate uses the same predicate. Models that are not loaded
  (`loaded: false`) stay in the list with a "not loaded" mark; picking one
  is allowed, it simply yields no suggestions until it is loaded. Shown for
  text threads
  only. The choice is per browser in `localStorage` (like the sidebar
  state). A stored model that is not in the current listing (other run-as
  token, model gone) is treated as Off with a helper text saying so; the
  stored choice is kept.
- **`ModelOption.fim`** and **`ModelOption.local`** are added to the
  frontend type.
- **Trigger.** After 300 ms without typing, when: a model is chosen and
  currently loaded (per the listing; the server's `409` is the authority),
  the
  thread is a text thread, the composer is focused, no selection, no IME
  composition, not streaming, and the draft has non-whitespace text. One
  request in flight; a keystroke does not abort it (every client abort is logged
  and recorded as an error usage row by the cores): a stale answer is discarded
  and the next request starts once it settled. Alias rows are not offered (the
  gate refuses a request a token override moves to another model). After a `409
  portal.chat_suggest_not_ready` the client stops asking until the listing
  reports the model loaded again.
- **Typing through.** If the user types exactly the next characters of the
  visible suggestion, the rest stays visible with no new request (as the
  extension's cache). Anything else clears it and restarts the pause.
- **Keys.** Tab with a visible suggestion inserts it at the cursor
  (`preventDefault`); without one, Tab behaves normally. Esc clears it.
  Enter keeps its current behaviour and ignores the suggestion. Moving the
  caret or clicking clears it.
- **Rendering.** An overlay layer behind a transparent-background textarea
  that mirrors the textarea's text, font, padding, line height, wrapping and
  scroll position; the suggestion is drawn there in a muted colour right
  after the caret text. The textarea itself never contains the suggestion.
- **History sent.** The last 6 text messages of the current thread (user and
  assistant), each cut to 1 000 characters; empty for a new thread.
- **Errors.** Silent in the composer. A failure shows as a small helper text
  under the suggestion picker, at most once a minute per message (as the
  extension's throttling); a 401 follows the portal's normal session
  handling.
- **i18n.** German and English strings for the picker, its helper texts
  and the "FIM" mark.

### Documentation

- A new ADR (next free number at finalize time; ADR-180 today — re-check,
  serial PRs collide), amending ADR-149's scope note to say the portal has
  its own door.
- `reference/api-surface.md`: the route row and the new error codes.
- Building-block and runtime view entries where the voice-chat-synth door is
  described.

### Tests

- Go: handler (auth, CSRF, body cap, validation codes, gate refusal,
  run-as), the vendor refusal, the not-loaded / at-cap `409` with no
  upstream call, no demand signal and nothing billed, FIM vs chat selection,
  prompt rendering and trimming, the cleaning
  port (table tests mirroring `postprocess.test.ts`), non-committing (no chat
  rows written), usage row recorded.
- Vitest: the suggestion hook (debounce, abort on keystroke, typing-through,
  Off/unavailable model, error throttling) and the composer (Tab accepts,
  Tab without suggestion moves focus, Esc clears, Enter sends only the typed
  text, IME).

## Left to the builder

- The exact system prompt wording and the history rendering, as long as
  the model completes the draft instead of answering it.
- How the overlay is built (wrapper component around the existing
  `TextField` is the expectation) and how it keeps scroll in sync.
- Internal reuse in Go: which existing helpers serve the FIM and chat legs
  non-streaming.
