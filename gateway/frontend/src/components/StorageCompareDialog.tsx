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
import { formatPortalError, formatPortalErrorWithDetail } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import {
  STORAGE_CATEGORY_LABEL,
  STORAGE_PLATFORMS,
  safeSegment,
  storagePackageLabel,
  variantOk,
} from './storagePackageName';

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
  // A field shows its error once typed into (an empty required one is plain).
  const errors = newTargetErrors(value, kind, versions);
  return (
    <Stack spacing={1} sx={{ pl: 4 }}>
      <TextField
        size="small"
        required
        label={t.storageUploadName}
        value={value.name}
        error={value.name !== '' && errors.name}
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
      {versions && (
        <TextField
          size="small"
          required={kind === 'binary'}
          label={t.storageUploadVersion}
          value={value.version}
          error={value.version !== '' && errors.version}
          onChange={set('version')}
        />
      )}
      {versions && (
        <TextField
          size="small"
          label={t.storageUploadVariant}
          value={value.variant}
          error={errors.variant}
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

// The result of the comparison: nothing in common, or the common files.
function CommonSection({
  common,
  ...rest
}: Readonly<{
  common: StorageCommonFile[] | null;
  firstId: string;
  selectable: boolean;
  chosen: string[];
  onToggle: (sha: string) => void;
  t: Translation;
}>) {
  if (!common) return null;
  if (common.length === 0) {
    return <Typography variant="body2">{rest.t.storageCompareNoCommon}</Typography>;
  }
  return (
    <>
      <Typography variant="subtitle2">{rest.t.storageCompareCommon}</Typography>
      <CommonFiles common={common} {...rest} />
    </>
  );
}

// The field problems of a new shared package, by the server's rules
// (checkNewSharedCoordinates): the name a safe segment; on an agent that keeps
// versions a binary's version a safe segment, a model's empty or one, and the
// variant none or a safe segment other than _, a model's only with a version.
// An agent without versions gets no version or variant (buildExtractBody).
function newTargetErrors(
  n: NewSharedPackage,
  kind: string,
  versions: boolean,
): { name: boolean; version: boolean; variant: boolean } {
  const name = !safeSegment(n.name);
  if (!versions) return { name, version: false, variant: false };
  const version = kind === 'binary' ? !safeSegment(n.version) : !versionOk(n.version);
  const variant =
    !variantOk(n.variant) || (kind === 'model' && n.variant !== '' && n.version === '');
  return { name, version, variant };
}

function versionOk(v: string): boolean {
  return v === '' || safeSegment(v);
}

function newTargetValid(n: NewSharedPackage, kind: string, versions: boolean): boolean {
  const e = newTargetErrors(n, kind, versions);
  return !e.name && !e.version && !e.variant;
}

// The refusal whose message names the field at fault.
const EXTRACT_DETAIL_CODES: ReadonlySet<string> = new Set(['storage.extract_invalid']);

// The request body: the chosen existing shared package, or the new one (an
// agent without versions keeps no version, variant or platform).
function buildExtractBody(
  packages: StoragePackage[],
  files: string[],
  target: string,
  fresh: NewSharedPackage,
  versions: boolean,
): ExtractRequest {
  const body: ExtractRequest = { package_ids: packages.map((p) => p.id), files };
  if (target !== NEW_TARGET) return { ...body, existing_shared_id: target };
  const bare = { ...fresh, version: '', variant: '', platform: '' };
  return { ...body, new: versions ? fresh : bare };
}

// Compares the packages on every opening; chosen are the files ticked for an
// extract (all of them at first).
function useCompare(
  open: boolean,
  api: StorageCompareDialogProps['api'],
  serverId: string,
  ids: string,
  t: Translation,
) {
  const [common, setCommon] = useState<StorageCommonFile[] | null>(null);
  const [chosen, setChosen] = useState<string[]>([]);
  const [error, setError] = useState('');
  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    setCommon(null);
    setError('');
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
  return { common, chosen, error, toggle };
}

// The extract target: an existing shared package that holds the files, or a new one.
function ExtractTargetPicker({
  existing,
  effective,
  onTarget,
  fresh,
  onFresh,
  kind,
  versions,
  t,
}: Readonly<{
  existing: StoragePackage[];
  effective: string;
  onTarget: (id: string) => void;
  fresh: NewSharedPackage;
  onFresh: (v: NewSharedPackage) => void;
  kind: string;
  versions: boolean;
  t: Translation;
}>) {
  return (
    <>
      <Typography variant="subtitle2">{t.storageExtractTarget}</Typography>
      <Typography variant="body2">{t.storageExtractIntro}</Typography>
      <RadioGroup value={effective} onChange={(e) => onTarget(e.target.value)}>
        {existing.map((c) => (
          <FormControlLabel
            key={c.id}
            value={c.id}
            control={<Radio size="small" />}
            label={storagePackageLabel(c)}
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
        <NewTargetForm value={fresh} onChange={onFresh} kind={kind} versions={versions} t={t} />
      )}
    </>
  );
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
  const ids = packages.map((p) => p.id).join('\n');
  const { common, chosen, error: compareError, toggle } = useCompare(open, api, serverId, ids, t);
  const [target, setTarget] = useState(NEW_TARGET);
  const [fresh, setFresh] = useState<NewSharedPackage>({
    name: '',
    version: '',
    variant: '',
    platform: '',
    category: packages[0]?.category ?? '',
  });
  const [submitError, setSubmitError] = useState('');
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!open) return;
    setSubmitError('');
    setBusy(false);
  }, [open]);

  const files = (common ?? []).map((c) => c.sha256).filter((s) => chosen.includes(s));
  const existing = canExtract ? existingTargets(packages, candidates, files) : [];
  const effective = existing.some((c) => c.id === target) ? target : NEW_TARGET;
  const showExtract = canExtract && !!common?.length;
  const newOk = effective !== NEW_TARGET || newTargetValid(fresh, kind, versions);
  const canStart = showExtract && !busy && files.length > 0 && newOk;

  const start = async () => {
    setSubmitError('');
    setBusy(true);
    try {
      await api.extractToSharedPackage(
        serverId,
        buildExtractBody(packages, files, effective, fresh, versions),
      );
      onDone();
      onClose();
    } catch (err) {
      setSubmitError(formatPortalErrorWithDetail(err, t, EXTRACT_DETAIL_CODES));
      setBusy(false);
    }
  };

  const error = compareError || submitError;
  return (
    <Dialog open={open} onClose={busy ? undefined : onClose} fullWidth maxWidth="md">
      <DialogTitle>
        {t.storageCompareTitle}: {packages.map((p) => storagePackageLabel(p)).join(', ')}
      </DialogTitle>
      <DialogContent>
        <Stack spacing={1.5} sx={{ mt: 1 }}>
          {error && <Alert severity="error">{error}</Alert>}
          <CommonSection
            common={common}
            firstId={packages[0]?.id ?? ''}
            selectable={canExtract}
            chosen={chosen}
            onToggle={toggle}
            t={t}
          />
          {showExtract && (
            <ExtractTargetPicker
              existing={existing}
              effective={effective}
              onTarget={setTarget}
              fresh={fresh}
              onFresh={setFresh}
              kind={kind}
              versions={versions}
              t={t}
            />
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
