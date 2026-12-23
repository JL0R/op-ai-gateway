// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import type { ModelOption, ModelServerRow } from '../api';
import type { Translation } from './shared/types';
import { SelectField } from './shared/SelectField';

export type ImageMappingChoice = { id: string; name: string };

const AUTO = 'auto';
const OFF = 'off';
const MAPPING_PREFIX = 'mapping:';

// The draft a token row opens with: the stored target, "auto" when none is stored.
export function codexImageDraftFromToken(token: { codex_image_target?: string }): string {
  return token.codex_image_target || AUTO;
}

// The image mappings the caller can see, for the target picker: every image
// model the caller's model listing offers, expanded to the (server, mapping)
// rows api.modelServers returns for it (already filtered to the servers the
// caller's provisioning reaches), kept when the row's image capability is a
// "yes". The backend re-checks the whole reach rule on save, so this list only
// has to offer plausible choices, never to be the authority.
export function imageMappingLoader(
  models: ModelOption[],
  modelServers: (name: string) => Promise<ModelServerRow[]>,
): () => Promise<ImageMappingChoice[]> {
  return async () => {
    const out: ImageMappingChoice[] = [];
    const seen = new Set<string>();
    const perModel = await Promise.all(
      models
        .filter((m) => m.image === true && m.is_group !== true)
        .map(async (m) => ({ model: m, rows: await modelServers(m.id).catch(() => []) })),
    );
    for (const { model, rows } of perModel) {
      for (const row of rows) {
        const image = (row.capabilities ?? []).some(
          (c) => c.capability === 'image' && c.verdict === 'yes',
        );
        if (!image || !row.mapping_id || seen.has(row.mapping_id)) continue;
        seen.add(row.mapping_id);
        out.push({ id: row.mapping_id, name: `${model.display_name} (${row.server_name})` });
      }
    }
    return out;
  };
}

// The per-token "Codex image generation" setting: Codex's built-in image tool
// always asks for gpt-image-2. Automatic resolves that name like any model, one
// entry per image mapping pins those requests to it (stored as mapping:<id>),
// Off turns the tool off. A stored mapping that no longer counts (disabled,
// removed, no longer reachable) stays selectable under its stored value and is
// marked, so a plain save sends it back unchanged.
export function TokenCodexImageField({
  t,
  idPrefix,
  value,
  onChange,
  loadImageMappings,
  token,
}: Readonly<{
  t: Translation;
  idPrefix: string;
  value: string;
  onChange: (next: string) => void;
  loadImageMappings: () => Promise<ImageMappingChoice[]>;
  // The stored token being edited; absent on the create form.
  token?: { codex_image_target?: string; codex_image_target_active?: boolean };
}>) {
  const [mappings, setMappings] = useState<ImageMappingChoice[]>([]);
  const loadRef = useRef(loadImageMappings);
  loadRef.current = loadImageMappings;
  useEffect(() => {
    let live = true;
    loadRef.current().then(
      (rows) => {
        if (live) setMappings(rows);
      },
      () => {
        // Best effort: only the stored value (if any) stays selectable.
        if (live) setMappings([]);
      },
    );
    return () => {
      live = false;
    };
  }, []);

  const options = mappings.map((m) => ({ value: MAPPING_PREFIX + m.id, label: m.name }));
  const storedTarget = token?.codex_image_target || AUTO;
  const lapsed =
    storedTarget.startsWith(MAPPING_PREFIX) && token?.codex_image_target_active === false;
  const known = new Set([AUTO, OFF, ...options.map((o) => o.value)]);
  // A value the list does not offer (a lapsed or not-listed stored mapping) is kept visible.
  if (!known.has(value)) {
    options.push({
      value,
      label: value === storedTarget && lapsed ? `${value} · ${t.tokenCodexImageLapsed}` : value,
    });
  }

  return (
    <SelectField
      id={`${idPrefix}-codex-image`}
      label={t.tokenCodexImageLabel}
      value={value}
      onChange={(e) => onChange(String(e.target.value))}
      helperText={
        lapsed && value === storedTarget
          ? `${t.tokenCodexImageNote} ${t.tokenCodexImageLapsedNote}`
          : t.tokenCodexImageNote
      }
      fullWidth
    >
      <option value={AUTO}>{t.tokenCodexImageAuto}</option>
      {options.map((o) => (
        <option key={o.value} value={o.value}>
          {o.label}
        </option>
      ))}
      <option value={OFF}>{t.tokenCodexImageOff}</option>
    </SelectField>
  );
}
