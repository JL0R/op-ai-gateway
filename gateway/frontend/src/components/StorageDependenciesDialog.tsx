// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import {
  Alert,
  Button,
  Checkbox,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControlLabel,
  Stack,
  Typography,
} from '@mui/material';
import type { StoragePackage } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';

export type StorageDependenciesDialogProps = Readonly<{
  serverId: string;
  // The package whose dependencies are edited.
  pkg: StoragePackage;
  // The ready shared packages it may depend on (same kind, compatible platform).
  candidates: StoragePackage[];
  // Names of every package of the server by id, for stored dependencies that
  // are no longer candidates.
  knownNames?: Record<string, string>;
  open: boolean;
  onClose: () => void;
  onSaved: () => void;
  t: Translation;
  api: Pick<PortalApi, 'setStoragePackageDependencies'>;
}>;

// A shared package's label: name, version and variant.
export function sharedPackageLabel(p: StoragePackage): string {
  const version = p.version ? ` ${p.version}` : '';
  const variant = p.variant ? ` (${p.variant})` : '';
  return `${p.name}${version}${variant}`;
}

export function StorageDependenciesDialog({
  serverId,
  pkg,
  candidates,
  knownNames = {},
  open,
  onClose,
  onSaved,
  t,
  api,
}: StorageDependenciesDialogProps) {
  const [chosen, setChosen] = useState<string[]>(pkg.dependencies);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');

  // Every opening starts from the stored dependencies.
  useEffect(() => {
    if (!open) return;
    setChosen(pkg.dependencies);
    setError('');
    setSaving(false);
  }, [open, pkg.dependencies]);

  // Stored dependencies that are no longer offered (not ready any more, or
  // gone): shown as unavailable so the operator can remove them.
  const unavailable = pkg.dependencies.filter((id) => !candidates.some((c) => c.id === id));

  const toggle = (id: string) =>
    setChosen((prev) => (prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]));

  const save = async () => {
    setError('');
    setSaving(true);
    try {
      await api.setStoragePackageDependencies(serverId, pkg.id, chosen);
      onSaved();
      onClose();
    } catch (err) {
      setError(formatPortalError(err, t));
      setSaving(false);
    }
  };

  return (
    <Dialog open={open} onClose={saving ? undefined : onClose} fullWidth maxWidth="sm">
      <DialogTitle>
        {t.storageDepsTitle}: {sharedPackageLabel(pkg)}
      </DialogTitle>
      <DialogContent>
        <Stack spacing={1} sx={{ mt: 1 }}>
          <Typography variant="body2">{t.storageDepsIntro}</Typography>
          {error && <Alert severity="error">{error}</Alert>}
          {candidates.length === 0 && (
            <Typography variant="body2">{t.storageDepsNoCandidates}</Typography>
          )}
          {unavailable.map((id) => (
            <FormControlLabel
              key={id}
              control={
                <Checkbox
                  checked={chosen.includes(id)}
                  disabled={saving}
                  onChange={() => toggle(id)}
                />
              }
              label={`${knownNames[id] ?? id} (${t.storageDepsUnavailable})`}
            />
          ))}
          {candidates.map((c) => (
            <FormControlLabel
              key={c.id}
              control={
                <Checkbox
                  checked={chosen.includes(c.id)}
                  disabled={saving}
                  onChange={() => toggle(c.id)}
                />
              }
              label={sharedPackageLabel(c)}
            />
          ))}
        </Stack>
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose} disabled={saving}>
          {t.storageDepsCancel}
        </Button>
        <Button variant="contained" disabled={saving} onClick={() => void save()}>
          {t.storageDepsSave}
        </Button>
      </DialogActions>
    </Dialog>
  );
}
