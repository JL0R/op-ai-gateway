# Image MCP server: model suggestions and warnings — short design

Status: draft for approval, 2026-12-20. Branch-local working file; removed before the PR.

## Intent

The built-in image MCP server (`builtin_images`, chapter `mcp-gateway.md` §9.1) has two settings:
- **"Bildmodelle"** (`models`): a free-text list, one id per line;
- **"Standardmodell"** (`default_model`): a free-text id.

Today nothing checks whether an id exists or can make images. A typo or a text model only shows up when a tool call fails with `model_not_allowed` or `edit_not_supported`.

The operator wants filling these fields to be comfortable. Both fields suggest the gateway's image models, and the portal warns about entries that will not work. Saving is never blocked by a warning.

## Approaches

The operator picked **C**.

- **A. Frontend only:** suggestions and warnings from the admin model listing. The least work, but script and API users get no feedback.
- **B. Backend only:** the save response carries warnings, and the frontend shows them after saving. No live hints while typing.
- **C. Both (chosen):** live suggestions and warnings in the editor, and the same warnings in the API's save response, so a script that creates or updates an image server learns about them too.

## Behaviour

**Source of truth.** Both sides read the admin management listing. In the backend that is `Service.ManageModels(ctx, principal)`; in the frontend it is `GET /api/portal/models?manage=1`. Per model it gives:
- `image`: the images endpoint would serve it;
- `image_edit`: the edits endpoint would serve it.

A model group row counts like a model; its flags are already AND-ed over the members. Managing built-in instances already needs the admin scope, so the caller can always read this listing.

**Warnings.** None of them blocks saving.

| Code | When |
|---|---|
| `mcp.image_model_unknown` | An id in `models` or `default_model` is not in the listing. Typical causes are a typo, a model not installed yet, or a user's vendor-account model, which the system listing does not carry. |
| `mcp.image_model_not_image` | The id is listed but has `image: false`. |
| `mcp.default_model_no_edit` | `default_model` is set and listed with `image: true` but `image_edit: false`, so `edit_image` without a `model` argument fails with `edit_not_supported`. |

**Unchanged.** `default_model` must still be in `models` when the list is set: `normalizeImages` returns `ErrSettingsInvalid`. The editor shows this case as an error, not a warning, because saving fails.

**Backend.**
- `McpServerDTO` gains `warnings: [{code, model}]` (`omitempty`).
- `warnings` is filled only for `builtin_images`, and only in the responses of `CreateMcpServer` and `UpdateMcpServer`.
- It is computed from the normalized settings against `ManageModels`, once per save.
- A failed listing read gives no warnings, rather than a failed save; the save itself already succeeded.
- `api-surface.md`, the openapi spec and §9.1 of the chapter document the field and the codes.

**Frontend.**
- "Bildmodelle" becomes a multi-value autocomplete with free input (MUI `Autocomplete` `multiple` `freeSolo`). The options are the listing's models with `image: true`, each with a secondary line: "generieren + bearbeiten" or "nur generieren".
- "Standardmodell" becomes a single autocomplete with free input. Its options are the selected models when the list is set, otherwise all image models.
- Each chip or field shows its warning live, with the same rules and codes as the backend. Labels come from i18n, in DE and EN.
- After saving, the warnings from the response are shown as a notice. The editor's live hints already cover the same cases.
- If the listing fails to load, the fields fall back to plain free input without warnings.

## Non-goals

- No hard validation of model existence.
- No suggestions for vendor-account models.
- No change to how calls pick or check models at run time (§9.2).

## Calls I made (correct me while reading)

- Warnings appear only in the create and update responses, not in GET or the list. This keeps reads cheap, and the editor computes its own hints on open anyway.
- A failed listing read means no warnings, never a failed save.
- The order of `models` stays as entered, because "first usable model" in §9.2 depends on it.

## Left to the builder

The exact component structure, the test cases (FE: options, live warnings, fallback; BE: each code, the listing failure, the non-images kinds), and the i18n wording within the existing tone.
