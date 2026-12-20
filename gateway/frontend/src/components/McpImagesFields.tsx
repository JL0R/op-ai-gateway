// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Autocomplete, Box, Chip, TextField } from '@mui/material';
import type { ModelOption } from '../api';
import { mcpImageWarnings, type McpImageWarning } from './mcpImageWarnings';
import type { Translation } from './shared/types';

// The images kind's form state.
export type ImagesDraft = { models: string[]; defaultModel: string };

export function mcpImageWarningText(t: Translation, code: string): string {
  if (code === 'mcp.image_model_unknown') return t.mcpImageWarningUnknown;
  if (code === 'mcp.image_model_not_image') return t.mcpImageWarningNotImage;
  if (code === 'mcp.default_model_no_edit') return t.mcpImageWarningDefaultNoEdit;
  return code;
}

function warningLines(t: Translation, warnings: McpImageWarning[]): string[] {
  return warnings.map((w) => `${w.model}: ${mcpImageWarningText(t, w.code)}`);
}

function trimmed(ids: string[]): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  for (const id of ids) {
    const v = id.trim();
    if (v === '' || seen.has(v)) continue;
    seen.add(v);
    out.push(v);
  }
  return out;
}

function Lines({ lines, fallback }: Readonly<{ lines: string[]; fallback?: string }>) {
  if (lines.length === 0) return <>{fallback}</>;
  return (
    <>
      {lines.map((l) => (
        <Box key={l} component="span" sx={{ display: 'block' }}>
          {l}
        </Box>
      ))}
    </>
  );
}

// The listing entry's second line: what the model can do with images.
function ModelOptionRow({
  t,
  id,
  info,
}: Readonly<{ t: Translation; id: string; info: ModelOption | undefined }>) {
  let secondary = '';
  if (info?.image) {
    secondary = info.image_edit ? t.mcpImagesModelCanEdit : t.mcpImagesModelGenerateOnly;
  }
  return (
    <Box sx={{ display: 'grid' }}>
      <span>{id}</span>
      {secondary && (
        <Box component="span" sx={{ typography: 'caption', color: 'text.secondary' }}>
          {secondary}
        </Box>
      )}
    </Box>
  );
}

export function McpImagesFields({
  t,
  draft,
  onChange,
  listing,
}: Readonly<{
  t: Translation;
  draft: ImagesDraft;
  onChange: (next: ImagesDraft) => void;
  // The gateway's model listing; null when it could not be read (plain inputs).
  listing: ModelOption[] | null;
}>) {
  const byId = new Map<string, ModelOption>();
  for (const m of listing ?? []) byId.set(m.id, m);
  const imageIds = (listing ?? []).filter((m) => m.image).map((m) => m.id);
  const selected = trimmed(draft.models);
  const defaultId = draft.defaultModel.trim();
  const defaultOptions = selected.length > 0 ? selected : imageIds;

  const warnings = mcpImageWarnings(draft.models, draft.defaultModel, listing);
  // The models field reports its own ids; the default's notes (including the
  // edit one) belong to the default field.
  const modelWarnings = warnings.filter(
    (w) => w.code !== 'mcp.default_model_no_edit' && selected.includes(w.model),
  );
  const defaultWarnings = warnings.filter((w) => w.model === defaultId);
  const notInList = defaultId !== '' && selected.length > 0 && !selected.includes(defaultId);
  const warned = new Map<string, string>();
  for (const w of modelWarnings) warned.set(w.model, mcpImageWarningText(t, w.code));

  return (
    <>
      <Autocomplete
        multiple
        freeSolo
        autoSelect
        id="mcp-images-models"
        options={imageIds}
        value={draft.models}
        onChange={(_, value) => onChange({ ...draft, models: trimmed(value) })}
        renderOption={(props, option) => {
          const { key, ...rest } = props;
          return (
            <li key={key} {...rest}>
              <ModelOptionRow t={t} id={option} info={byId.get(option)} />
            </li>
          );
        }}
        renderValue={(value, getTagProps) =>
          value.map((id, index) => {
            const { key, ...tagProps } = getTagProps({ index });
            const warning = warned.get(id);
            return (
              <Chip
                key={key}
                {...tagProps}
                label={id}
                size="small"
                color={warning ? 'warning' : 'default'}
                title={warning}
              />
            );
          })
        }
        renderInput={(params) => (
          <TextField
            {...params}
            label={t.mcpImagesModelsLabel}
            helperText={
              <Lines lines={warningLines(t, modelWarnings)} fallback={t.mcpImagesModelsHelp} />
            }
          />
        )}
      />
      <Autocomplete
        freeSolo
        id="mcp-images-default-model"
        options={defaultOptions}
        value={draft.defaultModel.trim() || null}
        inputValue={draft.defaultModel}
        onInputChange={(_, value) => onChange({ ...draft, defaultModel: value })}
        renderOption={(props, option) => {
          const { key, ...rest } = props;
          return (
            <li key={key} {...rest}>
              <ModelOptionRow t={t} id={option} info={byId.get(option)} />
            </li>
          );
        }}
        renderInput={(params) => (
          <TextField
            {...params}
            label={t.mcpImagesDefaultModelLabel}
            error={notInList}
            helperText={
              <Lines
                lines={[
                  ...(notInList ? [t.mcpImagesDefaultNotInList] : []),
                  ...warningLines(t, defaultWarnings),
                ]}
                fallback={t.mcpImagesDefaultModelHelp}
              />
            }
          />
        )}
      />
    </>
  );
}
