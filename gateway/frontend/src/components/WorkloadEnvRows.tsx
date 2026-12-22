// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Button, FormHelperText, Typography } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import type { Translation } from './shared/types';
import { Field } from './shared/Field';
import { duplicateNames, nextRowKey, rowActionLabel } from './WorkloadContainerSecrets';

// One plain environment variable row; key is a client-side React key, never sent.
export type EnvRow = { key: number; name: string; value: string };

export function envRowsFromMap(env: Readonly<Record<string, string>> | undefined): EnvRow[] {
  return Object.entries(env ?? {}).map(([k, v]) => ({ key: nextRowKey(), name: k, value: v }));
}

// The env map of the rows: a nameless row sends nothing.
export function envMapFromRows(rows: readonly EnvRow[]): Record<string, string> {
  const out: Record<string, string> = {};
  for (const row of rows) {
    const key = row.name.trim();
    if (key !== '') out[key] = row.value;
  }
  return out;
}

export function duplicateEnvNames(rows: readonly EnvRow[]): string[] {
  return duplicateNames(rows.map((r) => r.name));
}

// The environment variable rows of a container definition (shared by the
// container editor and the agent template editor).
export function WorkloadEnvRows({
  t,
  rows,
  onChange,
}: Readonly<{ t: Translation; rows: EnvRow[]; onChange: (rows: EnvRow[]) => void }>) {
  const update = (index: number, patch: Partial<EnvRow>) =>
    onChange(rows.map((row, i) => (i === index ? { ...row, ...patch } : row)));
  const dups = duplicateEnvNames(rows);
  return (
    <Box sx={{ display: 'grid', gap: 1 }}>
      <Typography variant="subtitle2">{t.workloadContainerEnvLabel}</Typography>
      {rows.map((row, index) => (
        <Box
          key={row.key}
          data-testid={`workload-env-${index}`}
          sx={{ display: 'flex', gap: 1, alignItems: 'center', flexWrap: 'wrap' }}
        >
          <Field
            id={`workload-env-name-${index}`}
            size="small"
            label={t.workloadContainerEnvNameLabel}
            value={row.name}
            onChange={(e) => update(index, { name: e.target.value })}
            sx={{ minWidth: 160 }}
          />
          <Field
            id={`workload-env-value-${index}`}
            size="small"
            label={t.workloadContainerEnvValueLabel}
            value={row.value}
            onChange={(e) => update(index, { value: e.target.value })}
            sx={{ flex: 1, minWidth: 220 }}
          />
          <Button
            type="button"
            size="small"
            color="secondary"
            aria-label={rowActionLabel(t.workloadContainerEnvRemove, row.name)}
            onClick={() => onChange(rows.filter((_, i) => i !== index))}
          >
            {t.workloadContainerEnvRemove}
          </Button>
        </Box>
      ))}
      {dups.length > 0 && (
        <FormHelperText error>{t.workloadContainerDuplicateNames(dups.join(', '))}</FormHelperText>
      )}
      <Box>
        <Button
          type="button"
          size="small"
          startIcon={<AddIcon />}
          onClick={() => onChange([...rows, { key: nextRowKey(), name: '', value: '' }])}
        >
          {t.workloadContainerEnvAdd}
        </Button>
      </Box>
    </Box>
  );
}
