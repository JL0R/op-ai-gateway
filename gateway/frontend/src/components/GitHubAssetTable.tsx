// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The asset table of the GitHub download dialog: one row per release asset,
// its guess shown until it is chosen and editable once it is, and below a
// chosen package the suggested shared dependencies to tick.

import {
  Box,
  Checkbox,
  FormControlLabel,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  TextField,
  Tooltip,
  Typography,
} from '@mui/material';
import type { GitHubAsset, GitHubRelease, StorageAgentStatus, StoragePackage } from '../api';
import type { Translation } from './shared/types';
import { formatBytes } from './shared/formatBytes';
import { STORAGE_PLATFORMS, safeSegment } from './storagePackageName';
import { sharedPackageLabel } from './StorageDependenciesDialog';
import { depKey, variantRequired, type AssetEdit, type AssetEdits } from './githubAssetEdits';

type Features = Pick<StorageAgentStatus, 'versions' | 'shared_packages'>;

export type GitHubAssetTableProps = Readonly<{
  release: GitHubRelease;
  chosen: number[];
  // The chosen shared assets: a suggestion of one of them shows ticked.
  depTargets: number[];
  edits: AssetEdits;
  status: Features;
  // The server's catalog: the labels of suggested existing shared packages.
  packages: StoragePackage[];
  disabled: boolean;
  onToggleAsset: (id: number, on: boolean) => void;
  onToggleDep: (id: number, key: string, on: boolean) => void;
  onEdit: (id: number, patch: Partial<AssetEdit>) => void;
  t: Translation;
}>;

type RowProps = Omit<GitHubAssetTableProps, 'release' | 'edits'> & {
  asset: GitHubAsset;
  edit: AssetEdit | undefined;
  release: GitHubRelease;
};

function columnCount(st: Features): number {
  return 4 + (st.versions ? 2 : 0) + (st.shared_packages ? 1 : 0);
}

function segmentError(value: string, required: boolean): boolean {
  if (value === '') return required;
  return value === '_' || !safeSegment(value);
}

// The editable coordinates of a chosen asset.
function EditCells({
  asset,
  edit,
  status,
  disabled,
  onEdit,
  t,
}: Readonly<{
  asset: GitHubAsset;
  edit: AssetEdit;
  status: Features;
  disabled: boolean;
  onEdit: (patch: Partial<AssetEdit>) => void;
  t: Translation;
}>) {
  const text = (
    col: string,
    value: string,
    error: boolean,
    key: 'name' | 'version' | 'variant',
  ) => (
    <TableCell>
      <TextField
        size="small"
        value={value}
        error={error}
        disabled={disabled}
        onChange={(e) => onEdit({ [key]: e.target.value })}
        slotProps={{ htmlInput: { 'aria-label': `${col}: ${asset.name}` } }}
      />
    </TableCell>
  );
  return (
    <>
      {text(t.githubColName, edit.name, segmentError(edit.name, true), 'name')}
      {text(t.githubColVersion, edit.version, segmentError(edit.version, true), 'version')}
      {status.versions && (
        <>
          {text(
            t.githubColVariant,
            edit.variant,
            segmentError(edit.variant, variantRequired(asset, true)),
            'variant',
          )}
          <TableCell>
            <TextField
              select
              size="small"
              value={edit.platform}
              disabled={disabled}
              onChange={(e) => onEdit({ platform: e.target.value })}
              slotProps={{
                select: { native: true },
                htmlInput: { 'aria-label': `${t.githubColPlatform}: ${asset.name}` },
              }}
            >
              <option value="">{t.storagePlatformUnknown}</option>
              {STORAGE_PLATFORMS.map((p) => (
                <option key={p} value={p}>
                  {p}
                </option>
              ))}
            </TextField>
          </TableCell>
        </>
      )}
      {status.shared_packages && (
        <TableCell>
          <Checkbox
            size="small"
            checked={edit.shared}
            disabled={disabled}
            onChange={(e) => onEdit({ shared: e.target.checked })}
            slotProps={{ input: { 'aria-label': `${t.githubColShared}: ${asset.name}` } }}
          />
        </TableCell>
      )}
    </>
  );
}

// The guessed coordinates of an asset not chosen (empty for one that cannot
// be imported).
function GuessCells({ edit, status }: Readonly<{ edit: AssetEdit | undefined; status: Features }>) {
  return (
    <>
      <TableCell>{edit?.name}</TableCell>
      <TableCell>{edit?.version}</TableCell>
      {status.versions && (
        <>
          <TableCell>{edit?.variant}</TableCell>
          <TableCell>{edit?.platform}</TableCell>
        </>
      )}
      {status.shared_packages && <TableCell>{edit?.shared ? '✓' : ''}</TableCell>}
    </>
  );
}

// The label of a suggested dependency: the release asset's name or the
// existing shared package.
function dependencyLabel(key: string, release: GitHubRelease, packages: StoragePackage[]): string {
  const id = key.slice(2);
  if (key.startsWith('a:')) {
    return release.assets.find((a) => String(a.id) === id)?.name ?? id;
  }
  const p = packages.find((x) => x.id === id);
  return p ? sharedPackageLabel(p) : id;
}

// The suggested dependencies of a chosen package; a ticked asset is chosen
// with it.
function DependencyRow({
  asset,
  edit,
  release,
  depTargets,
  packages,
  status,
  disabled,
  onToggleDep,
  t,
}: Readonly<RowProps & { edit: AssetEdit }>) {
  const keys = asset.suggested_dependencies.map(depKey);
  const ticked = (key: string) =>
    edit.deps.includes(key) && (!key.startsWith('a:') || depTargets.includes(Number(key.slice(2))));
  return (
    <TableRow>
      <TableCell colSpan={columnCount(status)} sx={{ pl: 6 }}>
        <Box role="group" aria-label={`${t.githubDependencies}: ${asset.name}`}>
          <Typography variant="caption" component="div">
            {t.githubDependencies}
          </Typography>
          {keys.map((key) => (
            <Box key={key} sx={{ display: 'flex', alignItems: 'center', gap: 1 }}>
              <FormControlLabel
                disabled={disabled}
                control={
                  <Checkbox
                    size="small"
                    checked={ticked(key)}
                    onChange={(e) => onToggleDep(asset.id, key, e.target.checked)}
                  />
                }
                label={dependencyLabel(key, release, packages)}
              />
              {key.startsWith('a:') && (
                <Typography variant="caption" color="text.secondary">
                  {t.githubDependencyImported}
                </Typography>
              )}
            </Box>
          ))}
        </Box>
      </TableCell>
    </TableRow>
  );
}

function AssetRow(props: Readonly<RowProps>) {
  const { asset, edit, chosen, status, disabled, onToggleAsset, onEdit, t } = props;
  const isChosen = asset.importable && chosen.includes(asset.id);
  const showDeps =
    isChosen &&
    !!edit &&
    status.shared_packages &&
    !edit.shared &&
    asset.suggested_dependencies.length > 0;
  return (
    <>
      <TableRow data-testid={`github-asset-${asset.id}`}>
        <TableCell padding="checkbox">
          <Tooltip title={asset.importable ? '' : t.githubNotImportable}>
            <span>
              <Checkbox
                size="small"
                checked={isChosen}
                disabled={!asset.importable || disabled}
                onChange={(e) => onToggleAsset(asset.id, e.target.checked)}
                slotProps={{ input: { 'aria-label': asset.name } }}
              />
            </span>
          </Tooltip>
        </TableCell>
        <TableCell sx={{ wordBreak: 'break-all' }}>
          <span>{asset.name}</span>
          <Typography variant="caption" component="div">
            {formatBytes(asset.size)}
          </Typography>
          {isChosen && !asset.guess.complete && (
            <Typography variant="caption" component="div" color="warning.main">
              {t.githubIncomplete}
            </Typography>
          )}
        </TableCell>
        {isChosen && edit ? (
          <EditCells
            asset={asset}
            edit={edit}
            status={status}
            disabled={disabled}
            onEdit={(patch) => onEdit(asset.id, patch)}
            t={t}
          />
        ) : (
          <GuessCells edit={edit} status={status} />
        )}
      </TableRow>
      {showDeps && <DependencyRow {...props} edit={edit} />}
    </>
  );
}

export function GitHubAssetTable(props: GitHubAssetTableProps) {
  const { release, edits, status, t } = props;
  return (
    <Table size="small" aria-label={t.githubAssetsHeading}>
      <TableHead>
        <TableRow>
          <TableCell padding="checkbox" />
          <TableCell>{t.githubColAsset}</TableCell>
          <TableCell>{t.githubColName}</TableCell>
          <TableCell>{t.githubColVersion}</TableCell>
          {status.versions && (
            <>
              <TableCell>{t.githubColVariant}</TableCell>
              <TableCell>{t.githubColPlatform}</TableCell>
            </>
          )}
          {status.shared_packages && <TableCell>{t.githubColShared}</TableCell>}
        </TableRow>
      </TableHead>
      <TableBody>
        {release.assets.map((a) => (
          <AssetRow key={a.id} {...props} asset={a} edit={edits[a.id]} />
        ))}
      </TableBody>
    </Table>
  );
}
