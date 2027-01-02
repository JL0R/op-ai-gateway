// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  Chip,
  FormControlLabel,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Tooltip,
  Typography,
} from '@mui/material';
import {
  STORAGE_MODEL_CATEGORIES,
  type PortalServer,
  type StorageAgentStatus,
  type StorageCatalog,
  type StoragePackage,
} from '../api';
import type { BadgeStatus, MessageKey, PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatPortalError } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { abortableSleep, type AbortableSleep } from './shared/abortableSleep';
import { Panel } from './shared/Panel';
import { StatusChip } from './shared/StatusChip';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { CopyPackageDialog } from './CopyPackageDialog';
import { GitHubSourcesSection } from './GitHubSourcesSection';
import { HFImportDialog, type HFImportDialogProps } from './HFImportDialog';
import { StorageUploadDialog, type StorageUploadDialogProps } from './StorageUploadDialog';
import { StorageCompareDialog } from './StorageCompareDialog';
import { StorageDependenciesDialog } from './StorageDependenciesDialog';
import { STORAGE_CATEGORY_LABEL, storagePackageLabel } from './storagePackageName';

const STATE_LABEL: Record<string, MessageKey> = {
  ingesting: 'storagePackageStateIngesting',
  ready: 'storagePackageStateReady',
  missing: 'storagePackageStateMissing',
  failed: 'storagePackageStateFailed',
  deleting: 'storagePackageStateDeleting',
};
const STATE_STATUS: Record<string, BadgeStatus> = {
  ingesting: 'standby',
  ready: 'active',
  missing: 'watch',
  failed: 'error',
  deleting: 'standby',
};

// While a package is ingesting or deleting the catalog reloads this often.
export const CATALOG_POLL_MS = 2000;

export type StorageCatalogSectionProps = Readonly<{
  t: Translation;
  api: Pick<
    PortalApi,
    | 'getStorageCatalog'
    | 'deleteStoragePackage'
    | 'createStorageUpload'
    | 'cancelStorageJob'
    | 'requestHFListing'
    | 'getHFListing'
    | 'createHFImport'
    | 'listCopyTargets'
    | 'createCopyJobs'
    | 'setStoragePackageDependencies'
    | 'compareStoragePackages'
    | 'extractToSharedPackage'
    | 'listGitHubSources'
    | 'createGitHubSource'
    | 'deleteGitHubSource'
    | 'requestGitHubListing'
    | 'getGitHubListing'
    | 'createGitHubImport'
    | 'updateGitHubSource'
    | 'setStoragePackageExcluded'
  >;
  server: PortalServer;
  // Passed through to the dialogs so tests can inject fakes.
  uploadFetcher?: NonNullable<StorageUploadDialogProps['fetcher']>;
  uploadSleep?: NonNullable<StorageUploadDialogProps['sleep']>;
  hfSleep?: NonNullable<HFImportDialogProps['sleep']>;
  // The wait between catalog reloads while a package is in flux.
  pollSleep?: AbortableSleep;
}>;

// Name, then version, then variant, so the variants of one version sit next
// to each other. Builds like b2 and b10 compare as numbers inside the strings.
const COLLATOR = new Intl.Collator(undefined, { numeric: true });
function comparePackages(a: StoragePackage, b: StoragePackage): number {
  return (
    COLLATOR.compare(a.name, b.name) ||
    COLLATOR.compare(a.version, b.version) ||
    COLLATOR.compare(a.variant, b.variant)
  );
}

function sourceLabel(p: StoragePackage, t: Translation): string {
  if (p.source === 'upload') return t.storageSourceUpload;
  if (p.source === 'huggingface' || p.source === 'hf') {
    return `${t.storageSourceHF} ${p.hf_repo}@${p.hf_revision.slice(0, 12)}`;
  }
  if (p.source === 'github') return `${t.storageSourceGitHub} ${p.gh_repo}@${p.gh_tag}`;
  return p.source;
}

// The ready shared packages p may depend on: same kind, and the same
// platform when both state one (the server refuses anything else).
function dependencyCandidates(p: StoragePackage, all: StoragePackage[]): StoragePackage[] {
  return all.filter(
    (c) =>
      c.shared &&
      c.id !== p.id &&
      c.state === 'ready' &&
      c.kind === p.kind &&
      (c.platform === '' || p.platform === '' || c.platform === p.platform),
  );
}

// Badges and relations under a package's name: shared, the dependants count
// and the shared packages it depends on.
function SharedInfo({
  p,
  all,
  t,
}: Readonly<{ p: StoragePackage; all: StoragePackage[]; t: Translation }>) {
  const deps = p.dependencies.map((id) => all.find((x) => x.id === id)).filter((x) => !!x);
  return (
    <>
      {p.shared && (
        <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
          <Chip size="small" color="info" label={t.storageSharedBadge} />
          {p.dependants.length > 0 && (
            <Typography variant="caption">
              {t.storageDependantsCount(p.dependants.length)}
            </Typography>
          )}
        </Stack>
      )}
      {deps.length > 0 && (
        <Typography variant="caption" component="div" sx={{ wordBreak: 'break-all' }}>
          {`${t.storageDependsOn}: ${deps.map((d) => storagePackageLabel(d)).join(', ')}`}
        </Typography>
      )}
    </>
  );
}

// The compare rules: 2 to 16 packages of one kind, all ready.
const MAX_COMPARE = 16;
function comparable(sel: StoragePackage[]): boolean {
  return (
    sel.length >= 2 &&
    sel.length <= MAX_COMPARE &&
    sel.every((p) => p.state === 'ready' && p.kind === sel[0].kind)
  );
}

// "N files already in shared package X" with the action that extracts the
// package's copies into it; only for who may manage and an agent that can.
function SuggestionBanner({
  p,
  all,
  onUse,
  t,
}: Readonly<{
  p: StoragePackage;
  all: StoragePackage[];
  onUse: (p: StoragePackage, sharedId: string, files: string[]) => void;
  t: Translation;
}>) {
  return (
    <>
      {p.shared_suggestions.map((s) => {
        const target = all.find((x) => x.id === s.shared_id);
        if (!target) return null;
        return (
          <Stack key={s.shared_id} direction="row" spacing={1} sx={{ alignItems: 'center' }}>
            <Typography variant="caption">
              {t.storageSuggestionText(s.files.length, storagePackageLabel(target))}
            </Typography>
            <Button
              size="small"
              aria-label={`${t.storageSuggestionUse} ${storagePackageLabel(p)}`}
              onClick={() => onUse(p, s.shared_id, s.files)}
            >
              {t.storageSuggestionUse}
            </Button>
          </Stack>
        );
      })}
    </>
  );
}

// The server refuses a dependency edit on a package being ingested or deleted.
function depsEditable(p: StoragePackage): boolean {
  return p.state !== 'ingesting' && p.state !== 'deleting';
}

function StateCell({ p, t }: Readonly<{ p: StoragePackage; t: Translation }>) {
  const k = STATE_LABEL[p.state];
  const text = k ? t[k] : p.state;
  const chip = <StatusChip status={STATE_STATUS[p.state] ?? 'standby'} label={text} />;
  if (p.state === 'missing') {
    return (
      <Tooltip title={t.storagePackageMissingHint}>
        <span>{chip}</span>
      </Tooltip>
    );
  }
  if (p.state === 'failed' && p.error) {
    return (
      <Stack spacing={0.5}>
        {chip}
        <Typography variant="caption" color="error">
          {formatChatRunErrorCode(p.error, t)}
        </Typography>
      </Stack>
    );
  }
  return chip;
}

// An image package's kind label and the first 12 digits of its index digest.
function ImageBadge({ p, t }: Readonly<{ p: StoragePackage; t: Translation }>) {
  const digest = (p.image?.index_digest ?? '').replace(/^sha256:/, '').slice(0, 12);
  return (
    <Stack direction="row" spacing={1} sx={{ alignItems: 'center', mt: 0.5 }}>
      <Chip size="small" variant="outlined" label={t.storageKindImage} />
      {digest && (
        <Box component="span" sx={{ fontFamily: 'monospace' }}>
          {digest}
        </Box>
      )}
    </Stack>
  );
}

function BinaryCell({ p, t }: Readonly<{ p: StoragePackage; t: Translation }>) {
  return (
    <TableCell>
      <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
        <span>{p.platform || t.storagePlatformUnknown}</span>
        {p.install_script && <Chip size="small" label={t.storageScriptBadge} />}
        {p.network && (
          <Tooltip title={t.storageNetworkHint}>
            <Chip size="small" variant="outlined" label={t.storageNetworkBadge} />
          </Tooltip>
        )}
      </Stack>
      {p.entrypoints.length > 0 && (
        <Typography variant="caption" component="div" sx={{ wordBreak: 'break-all' }}>
          {`${t.storageEntrypoints}: ${p.entrypoints.join(', ')}`}
        </Typography>
      )}
    </TableCell>
  );
}

type PackageRowProps = Readonly<{
  p: StoragePackage;
  all: StoragePackage[];
  withBinary: boolean;
  open: boolean;
  selected: boolean;
  canManage: boolean;
  canExtract: boolean;
  canEditDeps: boolean;
  onToggleFiles: () => void;
  onSelect: () => void;
  onUseSuggestion: (p: StoragePackage, sharedId: string, files: string[]) => void;
  onCopy: (p: StoragePackage) => void;
  onDeps: (p: StoragePackage) => void;
  onDelete: (p: StoragePackage) => void;
  onExclude: (p: StoragePackage, excluded: boolean) => void;
  // The package's clean-up exclusion request is pending.
  excluding: boolean;
  t: Translation;
}>;

// The name, its compare checkbox, the shared info and the suggestions.
function NameCell({
  p,
  all,
  selected,
  canExtract,
  onSelect,
  onUseSuggestion,
  t,
}: Pick<
  PackageRowProps,
  'p' | 'all' | 'selected' | 'canExtract' | 'onSelect' | 'onUseSuggestion' | 't'
>) {
  const ready = p.state === 'ready';
  return (
    <TableCell>
      <Stack direction="row" sx={{ alignItems: 'center' }}>
        {ready && (
          <Checkbox
            size="small"
            checked={selected}
            onChange={onSelect}
            slotProps={{
              input: { 'aria-label': `${t.storageCompareSelect} ${storagePackageLabel(p)}` },
            }}
          />
        )}
        <span>{p.name}</span>
      </Stack>
      <SharedInfo p={p} all={all} t={t} />
      {canExtract && ready && !p.shared && (
        <SuggestionBanner p={p} all={all} onUse={onUseSuggestion} t={t} />
      )}
    </TableCell>
  );
}

// The clean-up exclusion of a GitHub package (the retention of an auto
// source removes only GitHub packages), for managers like a delete; disabled
// while its request is pending, so answers cannot arrive out of order.
function ExcludeToggle({
  p,
  excluding,
  onExclude,
  t,
}: Pick<PackageRowProps, 'p' | 'excluding' | 'onExclude' | 't'>) {
  return (
    <FormControlLabel
      control={
        <Checkbox
          size="small"
          checked={p.exclude_from_cleanup}
          disabled={excluding}
          onChange={(e) => onExclude(p, e.target.checked)}
          slotProps={{
            input: { 'aria-label': `${t.storageExcludeFromCleanup} ${storagePackageLabel(p)}` },
          }}
        />
      }
      label={<Typography variant="caption">{t.storageExcludeFromCleanup}</Typography>}
    />
  );
}

function RowActions({
  p,
  open,
  canManage,
  canEditDeps,
  onToggleFiles,
  onCopy,
  onDeps,
  onDelete,
  onExclude,
  excluding,
  t,
}: Pick<
  PackageRowProps,
  | 'p'
  | 'open'
  | 'canManage'
  | 'canEditDeps'
  | 'onToggleFiles'
  | 'onCopy'
  | 'onDeps'
  | 'onDelete'
  | 'onExclude'
  | 'excluding'
  | 't'
>) {
  const hashes = open ? t.storageHideHashes : t.storageShowHashes;
  // Every action names the whole package: the rows of one name differ only
  // in version, variant or platform.
  const label = storagePackageLabel(p);
  return (
    <Stack direction="row" spacing={1}>
      {p.files.length > 0 && (
        <Button
          size="small"
          aria-expanded={open}
          aria-label={`${hashes} ${label}`}
          onClick={onToggleFiles}
        >
          {hashes}
        </Button>
      )}
      {p.state === 'ready' && p.kind !== 'image' && (
        <Button
          size="small"
          aria-label={`${t.storageCopyAction} ${label}`}
          onClick={() => onCopy(p)}
        >
          {t.storageCopyAction}
        </Button>
      )}
      {canEditDeps && !p.shared && depsEditable(p) && (
        <Button
          size="small"
          aria-label={`${t.storageDepsAction} ${label}`}
          onClick={() => onDeps(p)}
        >
          {t.storageDepsAction}
        </Button>
      )}
      {canManage && (
        <Button
          size="small"
          color="error"
          aria-label={`${t.storageDeletePackage} ${label}`}
          onClick={() => onDelete(p)}
        >
          {t.storageDeletePackage}
        </Button>
      )}
      {canManage && p.source === 'github' && (
        <ExcludeToggle p={p} excluding={excluding} onExclude={onExclude} t={t} />
      )}
    </Stack>
  );
}

// withBinary: the format and platform columns only binaries have.
function PackageRow(props: PackageRowProps) {
  const { p, withBinary, open, t } = props;
  return (
    <>
      <TableRow>
        <NameCell {...props} />
        <TableCell>
          {p.version}
          {p.kind === 'image' && <ImageBadge p={p} t={t} />}
        </TableCell>
        <TableCell>{p.variant}</TableCell>
        {withBinary && <TableCell>{p.archive_format}</TableCell>}
        {withBinary && <BinaryCell p={p} t={t} />}
        <TableCell>{formatBytes(p.size_bytes)}</TableCell>
        <TableCell>{sourceLabel(p, t)}</TableCell>
        <TableCell>
          <StateCell p={p} t={t} />
        </TableCell>
        <TableCell>
          <RowActions {...props} />
        </TableCell>
      </TableRow>
      {open && (
        <TableRow>
          <TableCell colSpan={withBinary ? 9 : 7}>
            {p.files.map((f) => (
              <Typography key={f.rel_path} variant="caption" component="div">
                {f.rel_path} ({formatBytes(f.size_bytes)}) <code>{f.sha256 ?? ''}</code>
              </Typography>
            ))}
          </TableCell>
        </TableRow>
      )}
    </>
  );
}

function useCatalog(api: StorageCatalogSectionProps['api'], serverId: string, t: Translation) {
  const [catalog, setCatalog] = useState<StorageCatalog | null>(null);
  const [error, setError] = useState('');
  const load = useCallback(async () => {
    try {
      setCatalog(await api.getStorageCatalog(serverId));
      setError('');
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  }, [api, serverId, t]);
  useEffect(() => {
    void load();
  }, [load]);
  // Shows a package as an endpoint answered it. The suggestions are computed
  // over the whole catalog only, so the row keeps its own.
  const replacePackage = useCallback(
    (dto: StoragePackage) =>
      setCatalog((c) =>
        c
          ? {
              ...c,
              packages: c.packages.map((p) =>
                p.id === dto.id ? { ...dto, shared_suggestions: p.shared_suggestions } : p,
              ),
            }
          : c,
      ),
    [],
  );
  return { catalog, error, setError, load, replacePackage };
}

// Reload every 2 s while a package is ingesting or deleting; the effect (and
// with it the loop) ends when none is, and on unmount.
function useCatalogPoll(
  inFlux: boolean,
  pollSleep: AbortableSleep | undefined,
  load: () => Promise<void>,
) {
  useEffect(() => {
    if (!inFlux) return;
    const ctl = new AbortController();
    const wait = pollSleep ?? abortableSleep;
    void (async () => {
      for (;;) {
        try {
          await wait(CATALOG_POLL_MS, ctl.signal);
        } catch {
          return;
        }
        if (ctl.signal.aborted) return;
        await load();
      }
    })();
    return () => ctl.abort();
  }, [inFlux, pollSleep, load]);
}

// The ids whose request is pending: run starts one request per id at a time
// (the ref guards a double click within one render; ids disables the control).
function usePendingIds() {
  const ref = useRef(new Set<string>());
  const [ids, setIds] = useState<string[]>([]);
  const run = async (id: string, fn: () => Promise<void>) => {
    if (ref.current.has(id)) return;
    ref.current.add(id);
    setIds((prev) => [...prev, id]);
    try {
      await fn();
    } finally {
      ref.current.delete(id);
      setIds((prev) => prev.filter((x) => x !== id));
    }
  };
  return { ids, run };
}

// A list of ids with a toggle for one of them.
function useIdList() {
  const [ids, setIds] = useState<string[]>([]);
  const toggle = (id: string) =>
    setIds((prev) => (prev.includes(id) ? prev.filter((x) => x !== id) : [...prev, id]));
  return { ids, setIds, toggle };
}

function missingParts(status: StorageAgentStatus | undefined, t: Translation): string[] {
  if (!status || status.effective) return [];
  const out: string[] = [];
  if (!status.declared) out.push(t.storageMissingDeclared);
  if (!status.binaries_dir) out.push(t.storageMissingBinariesDir);
  if (!status.models_dir) out.push(t.storageMissingModelsDir);
  return out;
}

// The model categories present, the known ones first.
function modelCategories(models: StoragePackage[]): string[] {
  const known = STORAGE_MODEL_CATEGORIES as readonly string[];
  return [
    ...STORAGE_MODEL_CATEGORIES.filter((c) => models.some((m) => m.category === c)),
    // A category a newer gateway adds still shows.
    ...Array.from(new Set(models.map((m) => m.category))).filter((c) => !known.includes(c)),
  ];
}

function CatalogHead({ withBinary, t }: Readonly<{ withBinary: boolean; t: Translation }>) {
  return (
    <TableHead>
      <TableRow>
        <TableCell>{t.storageColName}</TableCell>
        <TableCell>{t.storageColVersion}</TableCell>
        <TableCell>{t.storageColVariant}</TableCell>
        {withBinary && <TableCell>{t.storageColFormat}</TableCell>}
        {withBinary && <TableCell>{t.storageColPlatform}</TableCell>}
        <TableCell>{t.storageColSize}</TableCell>
        <TableCell>{t.storageColSource}</TableCell>
        <TableCell>{t.storageColState}</TableCell>
        <TableCell>{t.storageColActions}</TableCell>
      </TableRow>
    </TableHead>
  );
}

// One table of the catalog: a heading and the rows.
function CatalogTable({
  title,
  withBinary,
  rows,
  t,
}: Readonly<{
  title: string;
  withBinary: boolean;
  rows: ReactNode;
  t: Translation;
}>) {
  return (
    <Box sx={{ mb: 2 }}>
      <Typography component="h3" variant="subtitle1">
        {title}
      </Typography>
      <Table size="small" aria-label={title}>
        <CatalogHead withBinary={withBinary} t={t} />
        <TableBody>{rows}</TableBody>
      </Table>
    </Box>
  );
}

function CatalogToolbar({
  status,
  canManage,
  showCompare,
  canCompare,
  onCompare,
  onRefresh,
  onUpload,
  onHF,
  t,
}: Readonly<{
  status: StorageAgentStatus | undefined;
  canManage: boolean;
  showCompare: boolean;
  canCompare: boolean;
  onCompare: () => void;
  onRefresh: () => void;
  onUpload: () => void;
  onHF: () => void;
  t: Translation;
}>) {
  const token = status?.hf_token_configured ? t.storageHFTokenYes : t.storageHFTokenNo;
  return (
    <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
      {canManage && status && <Chip size="small" label={token} />}
      {showCompare && (
        <Button size="small" disabled={!canCompare} onClick={onCompare}>
          {t.storageCompareAction}
        </Button>
      )}
      <Button size="small" onClick={onRefresh}>
        {t.storageCatalogRefresh}
      </Button>
      {canManage && (
        <>
          <Button variant="contained" size="small" onClick={onUpload}>
            {t.storageUploadAction}
          </Button>
          <Button variant="outlined" size="small" onClick={onHF}>
            {t.storageImportHFAction}
          </Button>
        </>
      )}
    </Stack>
  );
}

type CatalogDialogsProps = Readonly<{
  server: PortalServer;
  api: StorageCatalogSectionProps['api'];
  status: StorageAgentStatus | undefined;
  packages: StoragePackage[];
  canExtract: boolean;
  uploadOpen: boolean;
  hfOpen: boolean;
  copying: StoragePackage | null;
  editingDeps: StoragePackage | null;
  comparing: StoragePackage[] | null;
  deleting: StoragePackage | null;
  close: (what: 'upload' | 'hf' | 'copy' | 'deps' | 'compare' | 'delete') => void;
  onReload: () => void;
  onCompared: () => void;
  onConfirmDelete: () => void;
  uploadFetcher: StorageCatalogSectionProps['uploadFetcher'];
  uploadSleep: StorageCatalogSectionProps['uploadSleep'];
  hfSleep: StorageCatalogSectionProps['hfSleep'];
  t: Translation;
}>;

function CatalogDialogs(d: CatalogDialogsProps) {
  const { server, api, status, packages, copying, editingDeps, comparing, deleting, t } = d;
  return (
    <>
      {status && (
        <>
          <StorageUploadDialog
            serverId={server.id}
            status={status}
            open={d.uploadOpen}
            onClose={() => d.close('upload')}
            onDone={d.onReload}
            t={t}
            api={api}
            fetcher={d.uploadFetcher}
            sleep={d.uploadSleep}
          />
          <HFImportDialog
            serverId={server.id}
            status={status}
            open={d.hfOpen}
            onClose={() => d.close('hf')}
            onDone={d.onReload}
            t={t}
            api={api}
            sleep={d.hfSleep}
          />
        </>
      )}
      {copying && (
        <CopyPackageDialog
          serverId={server.id}
          pkg={copying}
          dependencies={packages.filter((x) => copying.dependencies.includes(x.id))}
          open
          onClose={() => d.close('copy')}
          onDone={d.onReload}
          t={t}
          api={api}
        />
      )}
      {comparing && (
        <StorageCompareDialog
          serverId={server.id}
          packages={comparing}
          candidates={packages}
          canExtract={d.canExtract}
          versions={status?.versions ?? false}
          open
          onClose={() => d.close('compare')}
          onDone={d.onCompared}
          t={t}
          api={api}
        />
      )}
      {editingDeps && (
        <StorageDependenciesDialog
          serverId={server.id}
          pkg={editingDeps}
          candidates={dependencyCandidates(editingDeps, packages)}
          knownNames={Object.fromEntries(packages.map((x) => [x.id, storagePackageLabel(x)]))}
          open
          onClose={() => d.close('deps')}
          onSaved={d.onReload}
          t={t}
          api={api}
        />
      )}
      <ConfirmDialog
        open={deleting !== null}
        title={t.storageDeleteConfirmTitle}
        body={`${deleting ? storagePackageLabel(deleting) : ''}: ${t.storageDeleteConfirmBody}`}
        confirmLabel={t.storageDeletePackage}
        cancelLabel={t.storageDeleteCancel}
        onConfirm={d.onConfirmDelete}
        onCancel={() => d.close('delete')}
      />
    </>
  );
}

export function StorageCatalogSection({
  t,
  api,
  server,
  uploadFetcher,
  uploadSleep,
  hfSleep,
  pollSleep,
}: StorageCatalogSectionProps) {
  const { catalog, error, setError, load, replacePackage } = useCatalog(api, server.id, t);
  const expanded = useIdList();
  const selected = useIdList();
  const excluding = usePendingIds();
  const [uploadOpen, setUploadOpen] = useState(false);
  const [hfOpen, setHfOpen] = useState(false);
  const [deleting, setDeleting] = useState<StoragePackage | null>(null);
  const [copying, setCopying] = useState<StoragePackage | null>(null);
  const [editingDeps, setEditingDeps] = useState<StoragePackage | null>(null);
  const [comparing, setComparing] = useState<StoragePackage[] | null>(null);
  // Bumped by Refresh, so the GitHub sources reload with the catalog.
  const [sourcesKey, setSourcesKey] = useState(0);

  const status = catalog?.status;
  const canManage = catalog?.can_manage ?? false;
  const packages = catalog?.packages ?? [];
  useCatalogPoll(
    packages.some((p) => p.state === 'ingesting' || p.state === 'deleting'),
    pollSleep,
    load,
  );

  // Runs an action on the server, then reloads; a refusal shows inline.
  const act = async (run: () => Promise<unknown>) => {
    try {
      await run();
      await load();
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  };
  const confirmDelete = () => {
    const pkg = deleting;
    setDeleting(null);
    if (pkg) void act(() => api.deleteStoragePackage(server.id, pkg.id));
  };
  const setExcluded = (p: StoragePackage, excluded: boolean) =>
    excluding.run(p.id, async () => {
      try {
        replacePackage(await api.setStoragePackageExcluded(server.id, p.id, excluded));
      } catch (err) {
        setError(formatPortalError(err, t));
      }
    });
  const extractSuggestion = (p: StoragePackage, sharedId: string, files: string[]) =>
    act(() =>
      api.extractToSharedPackage(server.id, {
        package_ids: [p.id],
        files,
        existing_shared_id: sharedId,
      }),
    );

  // Extract and the suggestions need the manage right and an agent that holds
  // shared packages (it declares the content store with them; the server's
  // refusal covers a gateway that withdrew it).
  const canEditDeps = canManage && !!status?.shared_packages;
  const picked = packages.filter((p) => selected.ids.includes(p.id));
  const sorted = [...packages].sort(comparePackages);
  const binaries = sorted.filter((p) => p.kind === 'binary');
  const models = sorted.filter((p) => p.kind === 'model');
  const images = sorted.filter((p) => p.kind === 'image');
  const missing = missingParts(status, t);

  const row = (p: StoragePackage, withBinary: boolean) => (
    <PackageRow
      key={p.id}
      p={p}
      all={packages}
      withBinary={withBinary}
      open={expanded.ids.includes(p.id)}
      selected={selected.ids.includes(p.id)}
      canManage={canManage}
      canExtract={canEditDeps}
      canEditDeps={canEditDeps}
      onToggleFiles={() => expanded.toggle(p.id)}
      onSelect={() => selected.toggle(p.id)}
      onUseSuggestion={(pk, id, files) => void extractSuggestion(pk, id, files)}
      onCopy={setCopying}
      onDeps={setEditingDeps}
      onDelete={setDeleting}
      onExclude={(pk, excluded) => void setExcluded(pk, excluded)}
      excluding={excluding.ids.includes(p.id)}
      t={t}
    />
  );

  const closers = {
    upload: () => setUploadOpen(false),
    hf: () => setHfOpen(false),
    copy: () => setCopying(null),
    deps: () => setEditingDeps(null),
    compare: () => setComparing(null),
    delete: () => setDeleting(null),
  };

  return (
    <>
      <Panel
        titleId="storage-catalog-heading"
        title={`${t.storageCatalogTitle}: ${server.name}`}
        actions={
          <CatalogToolbar
            status={status}
            canManage={canManage}
            showCompare={packages.length > 1}
            canCompare={comparable(picked)}
            onCompare={() => setComparing(picked)}
            onRefresh={() => {
              setSourcesKey((k) => k + 1);
              void load();
            }}
            onUpload={() => setUploadOpen(true)}
            onHF={() => setHfOpen(true)}
            t={t}
          />
        }
      >
        {error && <Alert severity="error">{error}</Alert>}
        {status && !status.effective && (
          <Alert severity="warning" sx={{ mb: 2 }}>
            <strong>{t.storageCatalogNotConfigured}</strong>
            {missing.map((m) => (
              <Box key={m} component="div">
                {m}
              </Box>
            ))}
          </Alert>
        )}
        {catalog && packages.length === 0 && (
          <Typography variant="body2">{t.storageCatalogEmpty}</Typography>
        )}
        {binaries.length > 0 && (
          <CatalogTable
            title={t.storageCatalogBinaries}
            withBinary
            rows={binaries.map((p) => row(p, true))}
            t={t}
          />
        )}
        {images.length > 0 && (
          <CatalogTable
            title={t.storageCatalogImages}
            withBinary={false}
            rows={images.map((p) => row(p, false))}
            t={t}
          />
        )}
        {modelCategories(models).map((c) => {
          const key = STORAGE_CATEGORY_LABEL[c as keyof typeof STORAGE_CATEGORY_LABEL];
          return (
            <CatalogTable
              key={c}
              title={`${t.storageCatalogModels}: ${key ? t[key] : c}`}
              withBinary={false}
              rows={models.filter((m) => m.category === c).map((p) => row(p, false))}
              t={t}
            />
          );
        })}
      </Panel>
      {canManage && status?.github && (
        <GitHubSourcesSection
          t={t}
          api={api}
          serverId={server.id}
          status={status}
          packages={packages}
          refreshKey={sourcesKey}
          onImported={() => void load()}
        />
      )}
      <CatalogDialogs
        server={server}
        api={api}
        status={status}
        packages={packages}
        canExtract={canEditDeps}
        uploadOpen={uploadOpen}
        hfOpen={hfOpen}
        copying={copying}
        editingDeps={editingDeps}
        comparing={comparing}
        deleting={deleting}
        close={(what) => closers[what]()}
        onReload={() => void load()}
        onCompared={() => {
          selected.setIds([]);
          void load();
        }}
        onConfirmDelete={confirmDelete}
        uploadFetcher={uploadFetcher}
        uploadSleep={uploadSleep}
        hfSleep={hfSleep}
        t={t}
      />
    </>
  );
}
