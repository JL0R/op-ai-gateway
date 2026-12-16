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
  MenuItem,
  Radio,
  RadioGroup,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import {
  STORAGE_MODEL_CATEGORIES,
  type ExtractRequest,
  type NewSharedPackage,
  type StorageCommonFile,
  type StoragePackage,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { sharedPackageLabel } from './StorageDependenciesDialog';
import { STORAGE_CATEGORY_LABEL, STORAGE_PLATFORMS } from './storagePackageName';

export type StorageCompareDialogProps = Readonly<{
  serverId: string;
  // The packages compared (2 to 16, one kind, all ready).
  packages: StoragePackage[];
  // Every package of the server: the shared ones are the extract targets.
  candidates: StoragePackage[];
  // The caller may manage the server and its agent can extract; false makes
  // the dialog a plain comparison.
  canExtract: boolean;
  // The agent can hold a version, a variant and a platform.
  versions: boolean;
  open: boolean;
  onClose: () => void;
  onDone: () => void;
  t: Translation;
  api: Pick<PortalApi, 'compareStoragePackages' | 'extractToSharedPackage'>;
}>;

const NEW_TARGET = 'new';

// A shared package holds a content when its file list names it, or (a binary
// lists no files) when a selected package's suggestions say so.
function holds(shared: StoragePackage, sha: string, packages: StoragePackage[]): boolean {
  return (
    shared.files.some((f) => f.sha256 === sha) ||
    packages.some((p) =>
      p.shared_suggestions.some((s) => s.shared_id === shared.id && s.files.includes(sha)),
    )
  );
}

// The ready shared packages an extract of the files may use: of the kind, not
// one of the packages, a compatible platform, and already holding every file
// (a ready shared package never changes content). The server decides in the end.
function existingTargets(
  packages: StoragePackage[],
  all: StoragePackage[],
  files: string[],
): StoragePackage[] {
  const ids = new Set(packages.map((p) => p.id));
  return all.filter(
    (c) =>
      c.shared &&
      c.state === 'ready' &&
      c.kind === packages[0]?.kind &&
      !ids.has(c.id) &&
      packages.every((p) => c.platform === '' || p.platform === '' || c.platform === p.platform) &&
      files.every((sha) => holds(c, sha, packages)),
  );
}

function CommonFiles({
  common,
  firstId,
  selectable,
  chosen,
  onToggle,
  t,
}: Readonly<{
  common: StorageCommonFile[];
  firstId: string;
  selectable: boolean;
  chosen: string[];
  onToggle: (sha: string) => void;
  t: Translation;
}>) {
  return (
    <Stack spacing={0.5} aria-label={t.storageCompareCommon}>
      {common.map((c) => {
        const first = c.paths[firstId] ?? '';
        const others = Array.from(new Set(Object.values(c.paths))).filter((x) => x !== first);
        const label = first || c.sha256;
        return (
          <div key={c.sha256}>
            {selectable ? (
              <FormControlLabel
                control={
                  <Checkbox
                    size="small"
                    checked={chosen.includes(c.sha256)}
                    onChange={() => onToggle(c.sha256)}
                  />
                }
                label={label}
              />
            ) : (
              <Typography variant="body2">{label}</Typography>
            )}
            <Typography variant="caption" component="div" sx={{ wordBreak: 'break-all' }}>
              {formatBytes(c.size)} <code>{c.sha256}</code>
            </Typography>
            {others.map((o) => (
              <Typography key={o} variant="caption" component="div">
                {o}
              </Typography>
            ))}
          </div>
        );
      })}
    </Stack>
  );
}

type NewForm = Readonly<{
  value: NewSharedPackage;
  onChange: (v: NewSharedPackage) => void;
  kind: string;
  versions: boolean;
  t: Translation;
}>;

function NewTargetForm({ value, onChange, kind, versions, t }: NewForm) {
  const set = (k: keyof NewSharedPackage) => (e: { target: { value: string } }) =>
    onChange({ ...value, [k]: e.target.value });
  return (
    <Stack spacing={1} sx={{ pl: 4 }}>
      <TextField
        size="small"
        required
        label={t.storageUploadName}
        value={value.name}
        onChange={set('name')}
      />
      {kind === 'model' && (
        <TextField
          select
          size="small"
          label={t.storageUploadCategory}
          value={value.category}
          onChange={set('category')}
        >
          {STORAGE_MODEL_CATEGORIES.map((c) => (
            <MenuItem key={c} value={c}>
              {t[STORAGE_CATEGORY_LABEL[c]]}
            </MenuItem>
          ))}
        </TextField>
      )}
      {(kind === 'binary' || versions) && (
        <TextField
          size="small"
          required={kind === 'binary'}
          label={t.storageUploadVersion}
          value={value.version}
          onChange={set('version')}
        />
      )}
      {versions && (
        <TextField
          size="small"
          label={t.storageUploadVariant}
          value={value.variant}
          onChange={set('variant')}
        />
      )}
      {versions && kind === 'binary' && (
        <TextField
          select
          size="small"
          slotProps={{ select: { displayEmpty: true } }}
          label={t.storageUploadPlatform}
          value={value.platform}
          onChange={set('platform')}
        >
          <MenuItem value="">{t.storageExtractPlatformInherit}</MenuItem>
          {STORAGE_PLATFORMS.map((p) => (
            <MenuItem key={p} value={p}>
              {p}
            </MenuItem>
          ))}
        </TextField>
      )}
    </Stack>
  );
}

function newTargetValid(n: NewSharedPackage, kind: string): boolean {
  return n.name.trim() !== '' && (kind !== 'binary' || n.version.trim() !== '');
}

export function StorageCompareDialog({
  serverId,
  packages,
  candidates,
  canExtract,
  versions,
  open,
  onClose,
  onDone,
  t,
  api,
}: StorageCompareDialogProps) {
  const kind = packages[0]?.kind ?? '';
  const [common, setCommon] = useState<StorageCommonFile[] | null>(null);
  const [chosen, setChosen] = useState<string[]>([]);
  const [target, setTarget] = useState(NEW_TARGET);
  const [fresh, setFresh] = useState<NewSharedPackage>({
    name: '',
    version: '',
    variant: '',
    platform: '',
    category: kind === 'model' ? (packages[0]?.category ?? '') : '',
  });
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  // Every opening compares the packages afresh.
  const ids = packages.map((p) => p.id).join('\n');
  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    setCommon(null);
    setError('');
    setBusy(false);
    api.compareStoragePackages(serverId, ids.split('\n')).then(
      (res) => {
        if (cancelled) return;
        setCommon(res.common);
        setChosen(res.common.map((c) => c.sha256));
      },
      (err) => {
        if (!cancelled) setError(formatPortalError(err, t));
      },
    );
    return () => {
      cancelled = true;
    };
  }, [open, api, serverId, ids, t]);

  const toggle = (sha: string) =>
    setChosen((prev) => (prev.includes(sha) ? prev.filter((x) => x !== sha) : [...prev, sha]));

  const files = (common ?? []).map((c) => c.sha256).filter((s) => chosen.includes(s));
  const existing = canExtract ? existingTargets(packages, candidates, files) : [];
  const effective = existing.some((c) => c.id === target) ? target : NEW_TARGET;
  const canStart =
    canExtract &&
    !busy &&
    files.length > 0 &&
    (effective !== NEW_TARGET || newTargetValid(fresh, kind));

  const start = async () => {
    const body: ExtractRequest = { package_ids: packages.map((p) => p.id), files };
    if (effective === NEW_TARGET) {
      body.new = versions ? fresh : { ...fresh, version: '', variant: '', platform: '' };
    } else {
      body.existing_shared_id = effective;
    }
    setError('');
    setBusy(true);
    try {
      await api.extractToSharedPackage(serverId, body);
      onDone();
      onClose();
    } catch (err) {
      setError(formatPortalError(err, t));
      setBusy(false);
    }
  };

  return (
    <Dialog open={open} onClose={busy ? undefined : onClose} fullWidth maxWidth="md">
      <DialogTitle>
        {t.storageCompareTitle}: {packages.map((p) => sharedPackageLabel(p)).join(', ')}
      </DialogTitle>
      <DialogContent>
        <Stack spacing={1.5} sx={{ mt: 1 }}>
          {error && <Alert severity="error">{error}</Alert>}
          {common?.length === 0 && (
            <Typography variant="body2">{t.storageCompareNoCommon}</Typography>
          )}
          {common && common.length > 0 && (
            <>
              <Typography variant="subtitle2">{t.storageCompareCommon}</Typography>
              <CommonFiles
                common={common}
                firstId={packages[0]?.id ?? ''}
                selectable={canExtract}
                chosen={chosen}
                onToggle={toggle}
                t={t}
              />
            </>
          )}
          {canExtract && common && common.length > 0 && (
            <>
              <Typography variant="subtitle2">{t.storageExtractTarget}</Typography>
              <Typography variant="body2">{t.storageExtractIntro}</Typography>
              <RadioGroup value={effective} onChange={(e) => setTarget(e.target.value)}>
                {existing.map((c) => (
                  <FormControlLabel
                    key={c.id}
                    value={c.id}
                    control={<Radio size="small" />}
                    label={sharedPackageLabel(c)}
                  />
                ))}
                <FormControlLabel
                  value={NEW_TARGET}
                  control={<Radio size="small" />}
                  label={t.storageExtractTargetNew}
                />
              </RadioGroup>
              {existing.length === 0 && (
                <Typography variant="caption">{t.storageExtractNoExisting}</Typography>
              )}
              {effective === NEW_TARGET && (
                <NewTargetForm
                  value={fresh}
                  onChange={setFresh}
                  kind={kind}
                  versions={versions}
                  t={t}
                />
              )}
            </>
          )}
        </Stack>
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose} disabled={busy}>
          {t.storageCompareClose}
        </Button>
        {canExtract && (
          <Button variant="contained" disabled={!canStart} onClick={() => void start()}>
            {t.storageExtractStart}
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}
