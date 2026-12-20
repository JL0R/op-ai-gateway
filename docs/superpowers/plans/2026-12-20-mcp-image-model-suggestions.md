# Image MCP Model Suggestions Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** In the image MCP server editor, the "Bildmodelle" and "Standardmodell" fields suggest the gateway's image models and warn about unusable entries. The create/update API returns the same warnings.

**Architecture:**
- **Backend.** A pure function in `portal` computes the warnings from the normalized `mcpconf.ImagesSettings` and the admin model listing (`Service.ManageModels`). `CreateMcpServer` and `UpdateMcpServer` attach them to the returned `McpServerDTO` for kind `builtin_images`.
- **Frontend.** The editor loads `manageModels()` once and replaces the two free-text fields with MUI `Autocomplete` (`freeSolo`). It computes the same warnings live and shows the response warnings as an info toast after saving.

**Tech Stack:** Go (portal service), React + MUI + vitest (portal frontend), arc42 docs.

**Spec:** `docs/superpowers/specs/2026-12-20-mcp-image-model-suggestions-design.md`

## Global Constraints

- **Warning codes**, exactly these (dotted codes, matching the repo's error-code style):
  - `mcp.image_model_unknown`: the id is not in the listing.
  - `mcp.image_model_not_image`: listed, `image: false`.
  - `mcp.default_model_no_edit`: `default_model` is set and listed with `image: true` and `image_edit: false`.
- **Warning shape on the wire:** `{"code": "<code>", "model": "<id>"}`, in `McpServerDTO.warnings` (`omitempty`). Order: the `models` entries in their stored order, then the `default_model` entries.
- **Warnings never block saving.** The existing rule stays an error: `default_model` must be in `models` when `models` is set (`normalizeImages` → `ErrSettingsInvalid`).
- **Ids.** Each id is checked once: an id that is both in `models` and the default gets its `models` warning once, plus `mcp.default_model_no_edit` if that applies.
- **Empty listing.** An empty listing (`len(Data) == 0`, which is also what a failed read produces) yields **no warnings**. Ruling: `ManageModels` swallows read errors and returns empty data, and an empty listing must not flag every id.
- **Scope.** Warnings only for kind `builtin_images`, and only in the create/update responses; GET and the list never carry them.
- **Text rules.**
  - All UI text goes through i18n with DE and EN parity (`i18n.test.ts`).
  - No ES2023 lib methods (`findLast`, `toSorted`, …).
  - Prettier `format:check` passes.
  - Go passes `golangci-lint fmt --diff` and `golangci-lint run` (gofumpt, gocritic).
  - Sonar: no function above cognitive complexity 15 and no more than 7 parameters.
- **Commits.** English, with a substantive body, and no mention of Claude or AI.

## Review Focus

1. **A model group id** in `models`. Its `image`/`image_edit` flags are already AND-ed, so it is judged by its row like a model. The backend test pins a group row.
2. **Whitespace and duplicates** in the entered ids. The backend judges the normalized settings (trimmed, deduped). The frontend trims before matching, so ` sd-turbo ` is not "unknown". Both are tested.
3. **The listing fails to load in the editor.** The fields still accept free input, no warning is shown, and saving works. Tested in Task 2.
4. **The default is not in the set list.** The editor shows it as an error (saving would fail), not as a warning. Tested in Task 2.
5. **A vendor-account model** (prefixed id) that is not in the system listing. It is warned as unknown and still saved. The backend test covers an unknown id; the frontend test covers free input of an unlisted id.

---

### Task 1: Backend warnings in the create/update responses

**Files:**
- Create: `gateway/backend/internal/portal/service_mcp_image_warnings.go`
- Modify: `gateway/backend/internal/portal/service_mcp_servers.go` (the `McpServerDTO` struct, `CreateMcpServer`, `UpdateMcpServer`)
- Test: `gateway/backend/internal/portal/service_mcp_image_warnings_test.go`
- Docs, modify:
  - `docs/architecture/cross-cutting/mcp-gateway.md` §9.1: a "Warnings" paragraph after the settings table, with the three codes, when they fire, the empty-listing rule, and create/update only;
  - `docs/architecture/reference/api-surface.md`: the MCP server create/update rows name `warnings`;
  - the openapi spec of the portal API, with `McpServerWarning` and `warnings` on the server schema. Find it with `git grep -l "mcp-servers" -- '*.yaml' '*.yml' '*.json' docs gateway`; `make lint-docs` / `scripts/check-docs.sh` checks it.

**Interfaces:**
- Produces:
  - `type McpServerWarning struct { Code string \`json:"code"\`; Model string \`json:"model"\` }`
  - `McpServerDTO.Warnings []McpServerWarning \`json:"warnings,omitempty"\``
  - `func imageModelWarnings(set mcpconf.ImagesSettings, models []ModelDTO) []McpServerWarning`, which returns nil when nothing is wrong or `models` is empty.
  - Constants `McpWarnImageModelUnknown = "mcp.image_model_unknown"`, `McpWarnImageModelNotImage = "mcp.image_model_not_image"`, `McpWarnDefaultModelNoEdit = "mcp.default_model_no_edit"`.
- Consumes:
  - `Service.ManageModels(ctx, token auth.Token) ModelsResponse` (`service.go`);
  - `ModelDTO.ID`, `.Image`, `.ImageEdit`;
  - the parsed images settings type `mcpconf.ImagesSettings` (`Models []string`, `DefaultModel string`). Read how `CreateMcpServer` gets the normalized settings and reuse that value; do not parse twice.

- [ ] **Step 1: Write the failing table test `TestImageModelWarnings`** in `service_mcp_image_warnings_test.go`. The listing is `[]ModelDTO{{ID:"sd", Image:true, ImageEdit:true}, {ID:"flux", Image:true, ImageEdit:false}, {ID:"chat", Image:false}, {ID:"img-group", Image:true, ImageEdit:true, IsGroup:true}}`. Cases (settings → want):
  - `{Models:["sd","img-group"], DefaultModel:"sd"}` → nil
  - `{Models:["sd","typo","chat"]}` → `[{unknown,"typo"},{not_image,"chat"}]`
  - `{DefaultModel:"flux"}` (no list) → `[{default_model_no_edit,"flux"}]`
  - `{Models:["flux"], DefaultModel:"flux"}` → `[{default_model_no_edit,"flux"}]` (flux is fine in the list; only the default warning)
  - `{DefaultModel:"vendor/x"}` → `[{unknown,"vendor/x"}]`
  - `{Models:["chat"], DefaultModel:"chat"}` → `[{not_image,"chat"}]` (once, not twice)
  - any settings with an empty listing → nil
- [ ] **Step 2: Run it and confirm it fails to compile.** `cd gateway/backend && go test ./internal/portal/ -run TestImageModelWarnings`.
- [ ] **Step 3: Implement the constants, the type and `imageModelWarnings`** in `service_mcp_image_warnings.go`. Build an id→ModelDTO map once, then walk `Models` in order and then `DefaultModel`, with a seen-set for the per-id rule.
- [ ] **Step 4: Run it until it passes.** Same command.
- [ ] **Step 5: Write the failing service test `TestMcpImageServerSaveReturnsWarnings`** using the existing `newMcpFixture` helpers in `service_mcp_servers_test.go`:
  - Create a `builtin_images` server with `models: ["no-such-model"]` → the DTO has exactly `[{mcp.image_model_unknown, "no-such-model"}]`. This assumes the fixture listing is non-empty; if the fixture has no models, seed one text model the way `service_models_image_test.go` does.
  - Update it with `models: []` → no warnings.
  - A `builtin_web_search` create → `Warnings == nil`.
  - `GetMcpServer`/`ListMcpServers` of the images server → `Warnings == nil`.
- [ ] **Step 6: Wire it.** In `CreateMcpServer` and `UpdateMcpServer`, after the successful write and only for `mcpconf.KindImages`, set `dto.Warnings = imageModelWarnings(normalized, s.ManageModels(ctx, principal).Data)`. Keep each function at cognitive complexity 15 or less by extracting a small helper `withImageWarnings(ctx, principal, dto, settings) McpServerDTO` if needed.
- [ ] **Step 7: Run the tests until they pass.** `go test ./internal/portal/ -run 'TestImageModelWarnings|TestMcpImageServerSaveReturnsWarnings|TestMcpServer'`.
- [ ] **Step 8: Docs.** Update §9.1, `api-surface.md` and the openapi spec as listed under Files, then run `bash scripts/check-docs.sh` from the repo root until it says OK.
- [ ] **Step 9: Run the gates.** From `gateway/backend`:
  - `golangci-lint fmt --diff` prints nothing;
  - `golangci-lint run --timeout 20m` reports 0 issues;
  - `go vet ./...`;
  - `go test ./internal/portal/... ./internal/gateway/... ./internal/archtest/`.
- [ ] **Step 10: Commit** the new files, `service_mcp_servers.go` and the docs, as `feat(mcp): warn about unusable image models when an image server is saved`, with a body.

### Task 2: Editor suggestions and live warnings

**Files:**
- Create: `gateway/frontend/src/components/McpImagesFields.tsx` (move `McpImagesFields` out of `McpServerEditor.tsx`)
- Create: `gateway/frontend/src/components/mcpImageWarnings.ts` (the pure rule, a twin of the backend's)
- Modify:
  - `gateway/frontend/src/components/McpServerEditor.tsx`: load the listing, pass it in, toast after save;
  - `gateway/frontend/src/api/mcpServers.ts`: `McpServerWarning`, `warnings?` on `McpServer`;
  - `gateway/frontend/src/i18n.ts`: DE and EN.
- Test:
  - `gateway/frontend/src/components/mcpImageWarnings.test.ts`;
  - `gateway/frontend/src/components/McpImagesFields.test.tsx`;
  - extend the existing editor test file. Find it with `grep -l McpServerEditor src/components/*.test.tsx`.

**Interfaces:**
- Consumes:
  - `api.manageModels(): Promise<{ data: ModelOption[] }>`, with `ModelOption.id`, `.image?`, `.image_edit?`;
  - the Task 1 wire shape `warnings?: { code: string; model: string }[]` on create/update responses;
  - `useToast().showInfo(message)` from `components/shared/ToastProvider.tsx`.
- Produces:
  - `type McpImageWarningCode = 'mcp.image_model_unknown' | 'mcp.image_model_not_image' | 'mcp.default_model_no_edit'`;
  - `function mcpImageWarnings(models: string[], defaultModel: string, listing: ModelOption[] | null): { code: McpImageWarningCode; model: string }[]`, which returns `[]` when `listing` is null or empty and uses the same rules, order and per-id rule as the backend;
  - `McpImagesFields` props `{ t, draft: ImagesDraft, onChange, listing: ModelOption[] | null }`, where `ImagesDraft` becomes `{ models: string[]; defaultModel: string }`.

- [ ] **Step 1: Write the failing test `mcpImageWarnings.test.ts`.** Mirror the seven backend cases of Task 1 Step 1, plus:
  - `listing === null` → `[]`;
  - `' sd '` trimmed → no warning.
- [ ] **Step 2: Run it and confirm it fails.** `cd gateway/frontend && npx vitest run src/components/mcpImageWarnings.test.ts`.
- [ ] **Step 3: Implement `mcpImageWarnings`.**
- [ ] **Step 4: Run it until it passes.**
- [ ] **Step 5: Write the failing `McpImagesFields.test.tsx`.**
  - **Options.** With a listing of `sd` (image+edit), `flux` (image only) and `chat` (text), the models field offers `sd` and `flux` only, with the secondary text `t.mcpImagesModelCanEdit` and `t.mcpImagesModelGenerateOnly` respectively.
  - **Free input.** Typing `vendor/x` + Enter adds a chip that shows the warning text `t.mcpImageWarningUnknown`.
  - **No-edit default.** Selecting `flux` as default shows `t.mcpImageWarningDefaultNoEdit`.
  - **Default outside the list.** With models `["sd"]` and default `flux`, the default field shows `t.mcpImagesDefaultNotInList` as an error (`aria-invalid="true"`).
  - **No listing.** With `listing={null}`, free input works and no warning text renders.
  - **Default options.** With models `["sd"]`, the default field offers `sd` only; with models `[]`, it offers `sd` and `flux`.
- [ ] **Step 6: Implement `McpImagesFields.tsx`.**
  - Use MUI `Autocomplete multiple freeSolo` for models; chips show a warning color plus a title or tooltip with the text.
  - Use `Autocomplete freeSolo` for the default.
  - Option label = id; the secondary line comes from the flags.
  - Warnings are rendered as helper text under the field, one line per affected id, `"<id>: <text>"`.
  - `ImagesDraft` parsing in `McpServerEditor.tsx` (`str(stored,'models')` → array, stored as a list) and serialisation (`models: string[]` trimmed, empty dropped; `default_model` trimmed) are adjusted. The stored order is kept.
- [ ] **Step 7: Wire it in the editor.**
  - For kind `builtin_images`, `McpServerEditor` calls `api.manageModels()` once on mount and keeps `listing` (`null` on failure, no error shown).
  - After a successful create/update whose response has `warnings`, call `showInfo` once with `t.mcpImageWarningsSaved(n)` followed by the per-model lines.
  - Update `createMcpServer`/`updateMcpServer` return types so the update's response is used: today the update result is ignored.
- [ ] **Step 8: i18n.** Add DE and EN keys:
  - `mcpImagesModelCanEdit` ("generieren + bearbeiten" / "generate + edit");
  - `mcpImagesModelGenerateOnly` ("nur generieren" / "generate only");
  - `mcpImageWarningUnknown` ("Im Gateway nicht bekannt" / "Not known to the gateway");
  - `mcpImageWarningNotImage` ("Kann keine Bilder erzeugen" / "Cannot generate images");
  - `mcpImageWarningDefaultNoEdit` ("Kann nicht bearbeiten: edit_image ohne Modell schlägt fehl" / "Cannot edit: edit_image without a model fails");
  - `mcpImagesDefaultNotInList` ("Muss in der Liste der Bildmodelle stehen" / "Must be one of the image models");
  - `mcpImageWarningsSaved: (n: number) => string` ("Gespeichert, mit N Hinweis(en) zu Bildmodellen" / "Saved with N image model note(s)").

  Update `mcpImagesModelsHelp` so it no longer says "one per line": DE "Leer erlaubt jedes Bildmodell, das der Aufrufer nutzen darf.", EN "Empty allows every image model the caller may use."
- [ ] **Step 9: Editor test.** In the existing editor test file, add a case: the images editor saves, the mocked `updateMcpServer` returns `warnings: [{code:'mcp.image_model_unknown', model:'typo'}]`, and an info toast with `typo` appears. Add a second case: `manageModels` rejects, the editor still saves, and no warning renders.
- [ ] **Step 10: Run the gates.** From `gateway/frontend`:
  - `npx vitest run src/components/mcpImageWarnings.test.ts src/components/McpImagesFields.test.tsx <editor test> src/i18n.test.ts src/arch.test.ts`, then the full `npx vitest run --retry=2` once;
  - `npm run build`;
  - `npm run lint` (0 errors);
  - `npm run format:check`.
- [ ] **Step 11: Docs.** In `docs/architecture/cross-cutting/mcp-gateway.md` §9.1 (next to Task 1's "Warnings" paragraph), add one sentence: the portal editor offers the listing's image models (with "generate + edit" or "generate only") and shows the same warnings live. Then run `bash scripts/check-docs.sh`.
- [ ] **Step 12: Commit** as `feat(mcp): suggest image models and warn live in the image server editor`, with a body.
