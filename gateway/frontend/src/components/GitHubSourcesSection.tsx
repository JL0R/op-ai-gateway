// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useState } from 'react';
import {
  Alert,
  Button,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  TextField,
  Typography,
} from '@mui/material';
import type { GitHubSource, StorageAgentStatus, StoragePackage } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatDate, formatPortalError } from './shared/format';
import type { AbortableSleep } from './shared/abortableSleep';
import { Panel } from './shared/Panel';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { GitHubImportDialog } from './GitHubImportDialog';
import { GITHUB_MODE_LABEL, GitHubSourceSettingsDialog } from './GitHubSourceSettingsDialog';

export type GitHubSourcesSectionProps = Readonly<{
  t: Translation;
  api: Pick<
    PortalApi,
    | 'listGitHubSources'
    | 'createGitHubSource'
    | 'deleteGitHubSource'
    | 'requestGitHubListing'
    | 'getGitHubListing'
    | 'createGitHubImport'
    | 'updateGitHubSource'
  >;
  serverId: string;
  status: StorageAgentStatus;
  // The server's catalog, for the labels of suggested shared packages.
  packages: StoragePackage[];
  // Called once a download was queued (the catalog shows the new packages).
  onImported: () => void;
  // A change reloads the sources (the catalog's Refresh).
  refreshKey?: number;
  // Passed to the download dialog so tests can replace the poll wait.
  sleep?: AbortableSleep;
}>;

function useGitHubSources(
  api: GitHubSourcesSectionProps['api'],
  serverId: string,
  refreshKey: number,
  t: Translation,
) {
  const [sources, setSources] = useState<GitHubSource[] | null>(null);
  const [error, setError] = useState('');
  const load = useCallback(async () => {
    try {
      setSources(await api.listGitHubSources(serverId));
      setError('');
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  }, [api, serverId, t]);
  // Loads on mount and again whenever the caller's refresh key changes.
  useEffect(() => {
    void load();
  }, [load, refreshKey]);
  // Shows the source as the gateway answered a change.
  const replace = (src: GitHubSource) =>
    setSources((prev) => prev?.map((x) => (x.id === src.id ? src : x)) ?? prev);
  return { sources, error, setError, load, replace };
}

// The add form: a repository as owner/name (the gateway validates it).
function AddSource({
  onAdd,
  t,
}: Readonly<{ onAdd: (repo: string) => Promise<boolean>; t: Translation }>) {
  const [repo, setRepo] = useState('');
  const [busy, setBusy] = useState(false);
  const add = async () => {
    setBusy(true);
    if (await onAdd(repo.trim())) setRepo('');
    setBusy(false);
  };
  return (
    <Stack direction="row" spacing={1} sx={{ alignItems: 'center', mb: 2 }}>
      <TextField
        size="small"
        label={t.githubSourceRepo}
        value={repo}
        onChange={(e) => setRepo(e.target.value)}
        disabled={busy}
        sx={{ minWidth: 320 }}
      />
      <Button
        variant="outlined"
        size="small"
        disabled={busy || repo.trim() === ''}
        onClick={() => void add()}
      >
        {t.githubSourceAdd}
      </Button>
    </Stack>
  );
}

// The outcome of the source's last check or retention as one line: a
// rate-limit wait, a failure's code label, a retention waiting for the AI
// servers' inventories, or OK (a manual source is never checked).
function stateText(s: GitHubSource, t: Translation): string {
  switch (s.state) {
    case 'rate_limited':
      return t.githubSourceStateRateLimited;
    case 'error':
      return formatChatRunErrorCode(s.error, t);
    case 'retention_blocked':
      return t.githubSourceStateRetentionBlocked;
    case '':
      return s.mode === 'manual' ? t.githubSourceStateManual : t.githubSourceStateOk;
    default:
      return s.error ? formatChatRunErrorCode(s.error, t) : s.state;
  }
}

function stateColor(state: string): string {
  if (state === '') return 'text.primary';
  return state === 'error' ? 'error.main' : 'warning.main';
}

// When the source was last checked (a scheduled source not checked yet says so).
function checkedText(s: GitHubSource, t: Translation): string {
  const at = formatDate(s.last_checked_at, '');
  if (at) return t.githubSourceLastChecked(at);
  return s.mode === 'manual' ? '' : t.githubSourceNotChecked;
}

// The source's state, its last check, a notify source's notice of a new
// release with its download action, and the hint that a scheduled source
// tracking nothing checks nothing.
function SourceState({
  s,
  onDownloadTag,
  t,
}: Readonly<{ s: GitHubSource; onDownloadTag: (s: GitHubSource) => void; t: Translation }>) {
  const checked = checkedText(s, t);
  const notice = s.mode === 'notify' ? s.available_tag : '';
  return (
    <Stack spacing={0.5} sx={{ alignItems: 'flex-start' }}>
      <Typography variant="body2" color={stateColor(s.state)}>
        {stateText(s, t)}
      </Typography>
      {checked && (
        <Typography variant="caption" color="text.secondary">
          {checked}
        </Typography>
      )}
      {notice && (
        <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
          <Typography variant="body2" color="info.main">
            {t.githubSourceAvailable(notice)}
          </Typography>
          <Button
            size="small"
            aria-label={`${t.githubSourceDownload} ${notice}`}
            onClick={() => onDownloadTag(s)}
          >
            {t.githubSourceDownload}
          </Button>
        </Stack>
      )}
      {s.mode !== 'manual' && s.tracked.length === 0 && (
        <Typography variant="caption" color="warning.main">
          {t.githubSourceNoTracked}
        </Typography>
      )}
    </Stack>
  );
}

type RowActionsProps = Readonly<{
  onDownload: (s: GitHubSource) => void;
  onDownloadTag: (s: GitHubSource) => void;
  onSettings: (s: GitHubSource) => void;
  onRemove: (s: GitHubSource) => void;
  t: Translation;
}>;

function SourcesTable({
  sources,
  onDownload,
  onDownloadTag,
  onSettings,
  onRemove,
  t,
}: RowActionsProps & Readonly<{ sources: GitHubSource[] }>) {
  return (
    <Table size="small" aria-label={t.githubSourcesTitle}>
      <TableHead>
        <TableRow>
          <TableCell>{t.githubColRepo}</TableCell>
          <TableCell>{t.githubColMode}</TableCell>
          <TableCell>{t.githubColState}</TableCell>
          <TableCell>{t.githubColAdded}</TableCell>
          <TableCell>{t.storageColActions}</TableCell>
        </TableRow>
      </TableHead>
      <TableBody>
        {sources.map((s) => {
          const mode = GITHUB_MODE_LABEL[s.mode];
          return (
            <TableRow key={s.id}>
              <TableCell sx={{ wordBreak: 'break-all' }}>{s.repo}</TableCell>
              <TableCell>{mode ? t[mode] : s.mode}</TableCell>
              <TableCell>
                <SourceState s={s} onDownloadTag={onDownloadTag} t={t} />
              </TableCell>
              <TableCell>{formatDate(s.created_at, '')}</TableCell>
              <TableCell>
                <Stack direction="row" spacing={1}>
                  <Button
                    size="small"
                    variant="contained"
                    aria-label={`${t.githubSourceDownload} ${s.repo}`}
                    onClick={() => onDownload(s)}
                  >
                    {t.githubSourceDownload}
                  </Button>
                  <Button
                    size="small"
                    aria-label={`${t.githubSourceSettings} ${s.repo}`}
                    onClick={() => onSettings(s)}
                  >
                    {t.githubSourceSettings}
                  </Button>
                  <Button
                    size="small"
                    color="error"
                    aria-label={`${t.githubSourceRemove} ${s.repo}`}
                    onClick={() => onRemove(s)}
                  >
                    {t.githubSourceRemove}
                  </Button>
                </Stack>
              </TableCell>
            </TableRow>
          );
        })}
      </TableBody>
    </Table>
  );
}

// The download dialog's repository and the release it opens at (a notice's
// tag, else the newest); kept while the dialog closes.
function useDownload() {
  const [repo, setRepo] = useState('');
  const [tag, setTag] = useState('');
  const [open, setOpen] = useState(false);
  const start = (src: GitHubSource, at: string) => {
    setRepo(src.repo);
    setTag(at);
    setOpen(true);
  };
  return { repo, tag, open, start, close: () => setOpen(false) };
}

// The source whose settings are open, as it was when they opened; kept while
// the dialog closes so its title does not blank during the fade-out.
function useSettingsTarget() {
  const [source, setSource] = useState<GitHubSource | null>(null);
  const [open, setOpen] = useState(false);
  const start = (src: GitHubSource) => {
    setSource(src);
    setOpen(true);
  };
  return { source, open, start, close: () => setOpen(false) };
}

// The GitHub release sources of a storage server (shown to managers on an
// agent that declares storage_github): add and remove a repository, download
// assets of its releases into the catalog, change its mode, check interval,
// versions kept and tracked assets, and see its state and a new release.
export function GitHubSourcesSection({
  t,
  api,
  serverId,
  status,
  packages,
  onImported,
  refreshKey = 0,
  sleep,
}: GitHubSourcesSectionProps) {
  const { sources, error, setError, load, replace } = useGitHubSources(
    api,
    serverId,
    refreshKey,
    t,
  );
  const download = useDownload();
  const [removing, setRemoving] = useState<GitHubSource | null>(null);
  const settings = useSettingsTarget();

  const add = async (repo: string): Promise<boolean> => {
    try {
      await api.createGitHubSource(serverId, { repo });
      await load();
      return true;
    } catch (err) {
      setError(formatPortalError(err, t));
      return false;
    }
  };
  const confirmRemove = async () => {
    const src = removing;
    setRemoving(null);
    if (!src) return;
    try {
      await api.deleteGitHubSource(serverId, src.id);
      await load();
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  };

  return (
    <>
      <Panel titleId="storage-github-sources-heading" title={t.githubSourcesTitle}>
        {error && (
          <Alert severity="error" sx={{ mb: 2 }}>
            {error}
          </Alert>
        )}
        <AddSource onAdd={add} t={t} />
        {sources?.length === 0 && <Typography variant="body2">{t.githubSourcesEmpty}</Typography>}
        {sources && sources.length > 0 && (
          <SourcesTable
            sources={sources}
            onDownload={(s) => download.start(s, '')}
            onDownloadTag={(s) => download.start(s, s.available_tag)}
            onSettings={settings.start}
            onRemove={setRemoving}
            t={t}
          />
        )}
      </Panel>
      <GitHubImportDialog
        serverId={serverId}
        repo={download.repo}
        initialTag={download.tag}
        status={status}
        packages={packages}
        open={download.open}
        onClose={download.close}
        onDone={() => {
          // A queued download changes a source's notice and state too.
          onImported();
          void load();
        }}
        t={t}
        api={api}
        sleep={sleep}
      />
      <GitHubSourceSettingsDialog
        serverId={serverId}
        source={settings.source}
        open={settings.open}
        status={status}
        packages={packages}
        onClose={settings.close}
        onSaved={replace}
        t={t}
        api={api}
        sleep={sleep}
      />
      <ConfirmDialog
        open={removing !== null}
        title={t.githubSourceRemoveTitle}
        body={`${removing?.repo ?? ''}: ${t.githubSourceRemoveBody}`}
        confirmLabel={t.githubSourceRemove}
        cancelLabel={t.storageDeleteCancel}
        onConfirm={() => void confirmRemove()}
        onCancel={() => setRemoving(null)}
      />
    </>
  );
}
