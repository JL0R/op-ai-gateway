// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Button } from '@mui/material';
import type { Translation } from './shared/types';
import { Field } from './shared/Field';

// A write-only secret setting: the stored state is only "set" or "not set". The
// typed value replaces it, a cleared one is sent as "", an untouched field is
// left out of the request so the stored value is kept.
export type SecretState = { value: string; cleared: boolean };
export const untouched: SecretState = { value: '', cleared: false };

export function McpSecretField({
  t,
  id,
  label,
  stored,
  state,
  onChange,
}: Readonly<{
  t: Translation;
  id: string;
  label: string;
  stored: boolean;
  state: SecretState;
  onChange: (next: SecretState) => void;
}>) {
  let helperText: string | undefined;
  if (state.cleared) helperText = t.mcpSecretWillClear;
  else if (stored) helperText = t.mcpSecretKeepHint;
  return (
    <Box sx={{ display: 'grid', gap: 0.5 }} data-testid={`${id}-secret`}>
      <Field
        id={id}
        type="password"
        autoComplete="new-password"
        label={`${label} (${stored && !state.cleared ? t.mcpSecretSet : t.mcpSecretNotSet})`}
        value={state.value}
        onChange={(e) => onChange({ value: e.target.value, cleared: false })}
        disabled={state.cleared}
        helperText={helperText}
      />
      {stored && (
        <Box>
          <Button
            type="button"
            size="small"
            variant="text"
            color="secondary"
            onClick={() => onChange({ value: '', cleared: !state.cleared })}
          >
            {state.cleared ? t.mcpSecretUndoClear : t.mcpSecretClear}
          </Button>
        </Box>
      )}
    </Box>
  );
}

export function secretValue(state: SecretState): string | undefined {
  if (state.cleared) return '';
  return state.value === '' ? undefined : state.value;
}
