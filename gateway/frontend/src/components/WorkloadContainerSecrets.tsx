// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Button, FormHelperText, Typography } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import type { Translation } from './shared/types';
import { Field } from './shared/Field';

// One write-only secret row. A stored row knows only its name (the API never
// returns a value): typing a value replaces it, `cleared` removes it on save.
// A new row carries a name and a value the user typed.
export type SecretRow = {
  name: string;
  value: string;
  stored: boolean;
  cleared: boolean;
};

export function initialSecretRows(names: readonly string[]): SecretRow[] {
  return names.map((name) => ({ name, value: '', stored: true, cleared: false }));
}

// The PUT /secrets body the rows imply: set maps every typed value to its
// name (a replaced stored secret or a new one), clear lists the stored names
// marked for removal. An untouched stored row and a nameless new row send
// nothing.
export function secretChanges(rows: readonly SecretRow[]): {
  set: Record<string, string>;
  clear: string[];
} {
  const set: Record<string, string> = {};
  const clear: string[] = [];
  for (const row of rows) {
    const name = row.name.trim();
    if (row.stored && row.cleared) {
      clear.push(name);
    } else if (name !== '' && row.value !== '') {
      set[name] = row.value;
    }
  }
  return { set, clear };
}

// Secret environment variables of a container: stored names with a write-only
// replace input and a clear toggle, plus new name/value rows. Controlled: the
// editor sends secretChanges(rows) after it saved the container.
export function WorkloadContainerSecrets({
  t,
  rows,
  onChange,
}: Readonly<{
  t: Translation;
  rows: SecretRow[];
  onChange: (rows: SecretRow[]) => void;
}>) {
  const update = (index: number, patch: Partial<SecretRow>) =>
    onChange(rows.map((row, i) => (i === index ? { ...row, ...patch } : row)));
  let newIndex = 0;
  return (
    <Box sx={{ display: 'grid', gap: 1 }}>
      <Typography variant="subtitle2">{t.workloadContainerSecretsLabel}</Typography>
      <FormHelperText sx={{ mt: -0.5 }}>{t.workloadContainerSecretsHelp}</FormHelperText>
      {rows.map((row, index) => {
        if (row.stored) {
          return (
            <Box
              key={`stored-${row.name}`}
              data-testid={`workload-secret-${row.name}`}
              sx={{ display: 'flex', gap: 1, alignItems: 'center', flexWrap: 'wrap' }}
            >
              <Typography sx={{ minWidth: 160, fontFamily: 'monospace' }}>{row.name}</Typography>
              {row.cleared ? (
                <Typography variant="body2" color="text.secondary" sx={{ flex: 1 }}>
                  {t.workloadContainerSecretCleared}
                </Typography>
              ) : (
                <Field
                  id={`workload-secret-value-${row.name}`}
                  type="password"
                  size="small"
                  label={t.workloadContainerEnvValueLabel}
                  value={row.value}
                  autoComplete="new-password"
                  placeholder={t.workloadContainerSecretStoredPlaceholder}
                  onChange={(e) => update(index, { value: e.target.value })}
                  sx={{ flex: 1, minWidth: 220 }}
                />
              )}
              <Button
                type="button"
                size="small"
                color="secondary"
                onClick={() => update(index, { cleared: !row.cleared, value: '' })}
              >
                {row.cleared ? t.workloadContainerSecretUndoClear : t.workloadContainerSecretClear}
              </Button>
            </Box>
          );
        }
        const n = newIndex++;
        return (
          <Box
            key={`new-${index}`}
            data-testid={`workload-secret-new-${n}`}
            sx={{ display: 'flex', gap: 1, alignItems: 'center', flexWrap: 'wrap' }}
          >
            <Field
              id={`workload-secret-new-name-${n}`}
              size="small"
              label={t.workloadContainerEnvNameLabel}
              value={row.name}
              onChange={(e) => update(index, { name: e.target.value })}
              sx={{ minWidth: 160 }}
            />
            <Field
              id={`workload-secret-new-value-${n}`}
              type="password"
              size="small"
              label={t.workloadContainerEnvValueLabel}
              value={row.value}
              autoComplete="new-password"
              onChange={(e) => update(index, { value: e.target.value })}
              sx={{ flex: 1, minWidth: 220 }}
            />
            <Button
              type="button"
              size="small"
              color="secondary"
              onClick={() => onChange(rows.filter((_, i) => i !== index))}
            >
              {t.workloadContainerEnvRemove}
            </Button>
          </Box>
        );
      })}
      <Box>
        <Button
          type="button"
          size="small"
          startIcon={<AddIcon />}
          onClick={() =>
            onChange([...rows, { name: '', value: '', stored: false, cleared: false }])
          }
        >
          {t.workloadContainerSecretAdd}
        </Button>
      </Box>
    </Box>
  );
}
