// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The asset table of the GitHub download dialog in its track mode: one row
// per release asset with the pattern and the guessed coordinates a tracked
// entry would carry. Only an asset trackOf accepts can be ticked; one whose
// pattern is tracked already shows ticked and disabled.

import {
  Checkbox,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Tooltip,
  Typography,
} from '@mui/material';
import type { GitHubAsset, GitHubRelease, StorageAgentStatus } from '../api';
import type { Translation } from './shared/types';
import { trackOf } from './githubSourceRules';

export type GitHubTrackTableProps = Readonly<{
  release: GitHubRelease;
  chosen: number[];
  // The patterns the source tracks already.
  tracked: string[];
  status: Pick<StorageAgentStatus, 'versions'>;
  disabled: boolean;
  onToggle: (id: number, on: boolean) => void;
  t: Translation;
}>;

function hintOf(trackable: boolean, already: boolean, t: Translation): string {
  if (!trackable) return t.githubNotTrackable;
  return already ? t.githubAlreadyTracked : '';
}

function TrackRow({
  asset,
  release,
  chosen,
  tracked,
  status,
  disabled,
  onToggle,
  t,
}: Readonly<
  Omit<GitHubTrackTableProps, 'release'> & { asset: GitHubAsset; release: GitHubRelease }
>) {
  const entry = trackOf(asset, release.tag);
  const already = !!entry && tracked.includes(entry.pattern);
  const hint = hintOf(!!entry, already, t);
  return (
    <TableRow data-testid={`github-track-${asset.id}`}>
      <TableCell padding="checkbox">
        <Tooltip title={hint}>
          <span>
            <Checkbox
              size="small"
              checked={already || chosen.includes(asset.id)}
              disabled={!entry || already || disabled}
              onChange={(e) => onToggle(asset.id, e.target.checked)}
              slotProps={{ input: { 'aria-label': asset.name } }}
            />
          </span>
        </Tooltip>
      </TableCell>
      <TableCell sx={{ wordBreak: 'break-all' }}>
        <span>{asset.name}</span>
        {already && (
          <Typography variant="caption" component="div" color="text.secondary">
            {t.githubAlreadyTracked}
          </Typography>
        )}
      </TableCell>
      <TableCell sx={{ wordBreak: 'break-all', fontFamily: 'monospace' }}>
        {entry?.pattern}
      </TableCell>
      <TableCell>{entry?.name}</TableCell>
      {status.versions && (
        <>
          <TableCell>{entry?.variant}</TableCell>
          <TableCell>{entry?.platform}</TableCell>
        </>
      )}
    </TableRow>
  );
}

export function GitHubTrackTable(props: GitHubTrackTableProps) {
  const { release, status, t } = props;
  return (
    <Table size="small" aria-label={t.githubAssetsHeading}>
      <TableHead>
        <TableRow>
          <TableCell padding="checkbox" />
          <TableCell>{t.githubColAsset}</TableCell>
          <TableCell>{t.githubColPattern}</TableCell>
          <TableCell>{t.githubColName}</TableCell>
          {status.versions && (
            <>
              <TableCell>{t.githubColVariant}</TableCell>
              <TableCell>{t.githubColPlatform}</TableCell>
            </>
          )}
        </TableRow>
      </TableHead>
      <TableBody>
        {release.assets.map((a) => (
          <TrackRow key={a.id} {...props} asset={a} />
        ))}
      </TableBody>
    </Table>
  );
}
