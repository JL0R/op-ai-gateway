// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Button, Checkbox, FormControlLabel, FormHelperText, Typography } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import type { WorkloadVolume } from '../api';
import type { Translation } from './shared/types';
import { Field } from './shared/Field';
import { duplicateNames, nextRowKey, rowActionLabel } from './WorkloadContainerSecrets';

// The defaults of a new volume; the backend fills the same values for an absent
// pause and a 0 interval.
const DEFAULT_PAUSE = true;
const DEFAULT_INTERVAL_SECONDS = 60;

// One pre_snapshot argument; key is a client-side React key, never sent.
export type ArgRow = { key: number; value: string };

// One volume row; key is a client-side React key, never sent. The interval
// stays text while it is edited.
export type VolumeRow = {
  key: number;
  name: string;
  mountPath: string;
  pause: boolean;
  preSnapshot: ArgRow[];
  interval: string;
};

export function volumeRowsFromList(volumes: readonly WorkloadVolume[] | undefined): VolumeRow[] {
  return (volumes ?? []).map((v) => ({
    key: nextRowKey(),
    name: v.name,
    mountPath: v.mount_path,
    pause: v.pause,
    preSnapshot: v.pre_snapshot.map((value) => ({ key: nextRowKey(), value })),
    interval: String(v.sync_interval_seconds),
  }));
}

// The volumes the rows stand for, in the order of the rows.
export function volumesFromRows(rows: readonly VolumeRow[]): WorkloadVolume[] {
  return rows.map((r) => ({
    name: r.name.trim(),
    mount_path: r.mountPath.trim(),
    pause: r.pause,
    pre_snapshot: r.preSnapshot.map((a) => a.value),
    sync_interval_seconds: Number(r.interval),
  }));
}

// The backend's rules for a volume (normalizeWorkloadVolumes), mirrored so the
// form says what is wrong before a save is refused.
const VOLUME_NAME = /^[a-z0-9][a-z0-9_-]{0,62}$/;
const RESERVED_MOUNTS = ['/proc', '/sys', '/dev'];
export const MIN_VOLUME_INTERVAL = 10;
export const MAX_VOLUME_INTERVAL = 86400;
export const MAX_VOLUMES = 16;

// True for an absolute, clean path that is not / and not below /proc, /sys or /dev.
export function validMountPath(p: string): boolean {
  if (p.length < 2 || !p.startsWith('/')) return false;
  // eslint-disable-next-line no-control-regex
  if (/[\\\u0000-\u001f\u007f]/.test(p)) return false;
  const parts = p.slice(1).split('/');
  if (parts.some((part) => part === '' || part === '.' || part === '..')) return false;
  return !RESERVED_MOUNTS.some((r) => p === r || p.startsWith(`${r}/`));
}

function nests(a: string, b: string): boolean {
  return a === b || a.startsWith(`${b}/`) || b.startsWith(`${a}/`);
}

export type VolumeIssues = {
  name: boolean;
  mountPath: boolean;
  nested: boolean;
  interval: boolean;
  preSnapshot: boolean;
};

// The problems of each row, in row order: a name or path of an earlier row is
// what a later duplicate or nested one collides with.
export function volumeIssues(rows: readonly VolumeRow[]): VolumeIssues[] {
  return rows.map((row, i) => {
    const name = row.name.trim();
    const path = row.mountPath.trim();
    const interval = Number(row.interval);
    return {
      name: !VOLUME_NAME.test(name),
      mountPath: !validMountPath(path),
      nested:
        validMountPath(path) &&
        rows
          .slice(0, i)
          .some((o) => validMountPath(o.mountPath.trim()) && nests(o.mountPath.trim(), path)),
      interval:
        row.interval.trim() === '' ||
        !Number.isInteger(interval) ||
        interval < MIN_VOLUME_INTERVAL ||
        interval > MAX_VOLUME_INTERVAL,
      preSnapshot: row.preSnapshot.length > 0 && row.preSnapshot[0].value === '',
    };
  });
}

// True when the rows would be refused: a broken row, a duplicate name, or
// more than MAX_VOLUMES.
export function volumesInvalid(rows: readonly VolumeRow[]): boolean {
  return (
    rows.length > MAX_VOLUMES ||
    duplicateVolumeNames(rows).length > 0 ||
    volumeIssues(rows).some((v) => v.name || v.mountPath || v.nested || v.interval || v.preSnapshot)
  );
}

export function duplicateVolumeNames(rows: readonly VolumeRow[]): string[] {
  return duplicateNames(rows.map((r) => r.name));
}

// The helper text of a row's mount path: an invalid path first, then one nested in
// (or around) an earlier row's.
function mountPathHelperText(t: Translation, issues: VolumeIssues): string | undefined {
  if (issues.mountPath) return t.workloadVolumePathInvalid;
  if (issues.nested) return t.workloadVolumePathNested;
  return undefined;
}

// The volume list of a container definition: name, mount path, pause,
// pre_snapshot (one Field per argument) and the snapshot interval.
export function WorkloadVolumeRows({
  t,
  rows,
  onChange,
}: Readonly<{ t: Translation; rows: VolumeRow[]; onChange: (rows: VolumeRow[]) => void }>) {
  const update = (index: number, patch: Partial<VolumeRow>) =>
    onChange(rows.map((row, i) => (i === index ? { ...row, ...patch } : row)));
  const dups = duplicateVolumeNames(rows);
  const issues = volumeIssues(rows);
  return (
    <Box sx={{ display: 'grid', gap: 1 }}>
      <Typography variant="subtitle2">{t.workloadVolumesLabel}</Typography>
      <FormHelperText sx={{ mt: 0 }}>{t.workloadVolumesHelp}</FormHelperText>
      {rows.map((row, index) => (
        <Box
          key={row.key}
          data-testid={`workload-volume-${index}`}
          sx={{
            display: 'grid',
            gap: 1,
            p: 1.5,
            border: 1,
            borderColor: 'divider',
            borderRadius: 1,
          }}
        >
          <Box sx={{ display: 'flex', gap: 1, alignItems: 'center', flexWrap: 'wrap' }}>
            <Field
              id={`workload-volume-name-${index}`}
              size="small"
              label={t.workloadVolumeNameLabel}
              value={row.name}
              onChange={(e) => update(index, { name: e.target.value })}
              error={issues[index].name}
              helperText={issues[index].name ? t.workloadVolumeNameInvalid : undefined}
              sx={{ minWidth: 160 }}
            />
            <Field
              id={`workload-volume-path-${index}`}
              size="small"
              label={t.workloadVolumeMountPathLabel}
              value={row.mountPath}
              onChange={(e) => update(index, { mountPath: e.target.value })}
              error={issues[index].mountPath || issues[index].nested}
              helperText={mountPathHelperText(t, issues[index])}
              sx={{ flex: 1, minWidth: 220 }}
            />
            <Field
              id={`workload-volume-interval-${index}`}
              size="small"
              type="number"
              label={t.workloadVolumeIntervalLabel}
              value={row.interval}
              onChange={(e) => update(index, { interval: e.target.value })}
              inputProps={{ min: MIN_VOLUME_INTERVAL, max: MAX_VOLUME_INTERVAL, step: 1 }}
              error={issues[index].interval}
              helperText={issues[index].interval ? t.workloadVolumeIntervalInvalid : undefined}
              sx={{ width: 190 }}
            />
            <Button
              type="button"
              size="small"
              color="secondary"
              aria-label={rowActionLabel(t.workloadVolumeRemove, row.name)}
              onClick={() => onChange(rows.filter((_, i) => i !== index))}
            >
              {t.workloadVolumeRemove}
            </Button>
          </Box>
          <Box>
            <FormControlLabel
              control={
                <Checkbox
                  checked={row.pause}
                  onChange={(e) => update(index, { pause: e.target.checked })}
                />
              }
              label={t.workloadVolumePauseLabel}
            />
            <FormHelperText sx={{ mt: -0.5, ml: 4 }}>{t.workloadVolumePauseHelp}</FormHelperText>
          </Box>
          <Box sx={{ display: 'grid', gap: 1 }}>
            <Typography variant="body2">{t.workloadVolumePreSnapshotLabel}</Typography>
            {row.preSnapshot.map((arg, argIndex) => (
              <Box
                key={arg.key}
                data-testid={`workload-volume-${index}-arg-${argIndex}`}
                sx={{ display: 'flex', gap: 1, alignItems: 'center' }}
              >
                <Field
                  id={`workload-volume-${index}-arg-${argIndex}`}
                  size="small"
                  label={t.workloadVolumeArgLabel}
                  value={arg.value}
                  onChange={(e) =>
                    update(index, {
                      preSnapshot: row.preSnapshot.map((a, i) =>
                        i === argIndex ? { ...a, value: e.target.value } : a,
                      ),
                    })
                  }
                  sx={{ flex: 1 }}
                />
                <Button
                  type="button"
                  size="small"
                  color="secondary"
                  onClick={() =>
                    update(index, { preSnapshot: row.preSnapshot.filter((_, i) => i !== argIndex) })
                  }
                >
                  {t.workloadVolumeArgRemove}
                </Button>
              </Box>
            ))}
            <FormHelperText sx={{ mt: 0 }} error={issues[index].preSnapshot}>
              {issues[index].preSnapshot
                ? t.workloadVolumePreSnapshotInvalid
                : t.workloadVolumePreSnapshotHelp}
            </FormHelperText>
            <Box>
              <Button
                type="button"
                size="small"
                startIcon={<AddIcon />}
                onClick={() =>
                  update(index, {
                    preSnapshot: [...row.preSnapshot, { key: nextRowKey(), value: '' }],
                  })
                }
              >
                {t.workloadVolumeArgAdd}
              </Button>
            </Box>
          </Box>
        </Box>
      ))}
      {rows.length > MAX_VOLUMES && (
        <FormHelperText error>{t.workloadVolumesTooMany(MAX_VOLUMES)}</FormHelperText>
      )}
      {dups.length > 0 && (
        <FormHelperText error>{t.workloadContainerDuplicateNames(dups.join(', '))}</FormHelperText>
      )}
      <Box>
        <Button
          type="button"
          size="small"
          startIcon={<AddIcon />}
          onClick={() =>
            onChange([
              ...rows,
              {
                key: nextRowKey(),
                name: '',
                mountPath: '',
                pause: DEFAULT_PAUSE,
                preSnapshot: [],
                interval: String(DEFAULT_INTERVAL_SECONDS),
              },
            ])
          }
        >
          {t.workloadVolumeAdd}
        </Button>
      </Box>
    </Box>
  );
}
