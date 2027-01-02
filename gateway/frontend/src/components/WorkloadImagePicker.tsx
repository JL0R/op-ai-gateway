// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { Box, FormHelperText } from '@mui/material';
import { IMAGE_REGISTRY_HOST, type WorkloadImageChoice } from '../api';
import type { Translation } from './shared/types';
import { SelectField } from './shared/SelectField';

// The catalog image and version a reference names ('' and '' for a reference
// the choices do not contain).
export function choiceOfReference(
  choices: WorkloadImageChoice[],
  reference: string,
): { name: string; version: string } {
  const prefix = `${IMAGE_REGISTRY_HOST}/`;
  if (!reference.startsWith(prefix)) return { name: '', version: '' };
  for (const c of choices) {
    const v = c.versions.find((x) => x.reference === reference);
    if (v) return { name: c.name, version: v.version };
  }
  return { name: '', version: '' };
}

// The latest version of a choice (the first one flagged, else the first: the
// list is newest first); undefined for an image without versions.
export function latestChoiceVersion(choice: WorkloadImageChoice | undefined) {
  return choice?.versions.find((v) => v.latest) ?? choice?.versions[0];
}

// The picker of the definition editors: a catalog image, then one of its
// versions (the latest by default). Picking writes the reference through
// onPick; typing a registry reference in the field beside it stays possible.
export function WorkloadImagePicker({
  t,
  idPrefix,
  choices,
  value,
  onPick,
}: Readonly<{
  t: Translation;
  idPrefix: string;
  choices: WorkloadImageChoice[];
  // The current image reference of the field.
  value: string;
  onPick: (reference: string) => void;
}>) {
  const current = choiceOfReference(choices, value);
  const [picked, setPicked] = useState(current.name);
  // Follows the field: a reference typed or written from outside wins.
  const name = current.name || (choices.some((c) => c.name === picked) ? picked : '');
  const choice = choices.find((c) => c.name === name);
  const version = current.version || latestChoiceVersion(choice)?.version || '';

  if (choices.length === 0) return null;

  function pickImage(next: string) {
    setPicked(next);
    // "Own reference" empties the field for a typed registry reference.
    if (next === '') {
      onPick('');
      return;
    }
    const latest = latestChoiceVersion(choices.find((c) => c.name === next));
    if (latest) onPick(latest.reference);
  }

  function pickVersion(next: string) {
    const v = choice?.versions.find((x) => x.version === next);
    if (v) onPick(v.reference);
  }

  return (
    <Box>
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <SelectField
          id={`${idPrefix}-catalog-image`}
          label={t.workloadImagePickerImage}
          value={name}
          onChange={(e) => pickImage(e.target.value)}
        >
          <option value="">{t.workloadImagePickerNone}</option>
          {choices.map((c) => (
            <option key={c.name} value={c.name}>
              {c.name}
            </option>
          ))}
        </SelectField>
        <SelectField
          id={`${idPrefix}-catalog-version`}
          label={t.workloadImagePickerVersion}
          value={name ? version : ''}
          disabled={!choice}
          onChange={(e) => pickVersion(e.target.value)}
        >
          {(choice?.versions ?? []).map((v) => (
            <option key={v.version} value={v.version}>
              {v.latest ? t.workloadImagePickerLatest(v.version) : v.version}
            </option>
          ))}
        </SelectField>
      </Box>
      <FormHelperText>{t.workloadImagePickerHelp}</FormHelperText>
    </Box>
  );
}
