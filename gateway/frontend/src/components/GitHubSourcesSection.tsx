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
import { formatDate, formatPortalError } from './shared/format';
import type { AbortableSleep } from './shared/abortableSleep';
import { Panel } from './shared/Panel';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { GitHubImportDialog } from './GitHubImportDialog';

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
  >;
  serverId: string;
  status: StorageAgentStatus;
  // The server's catalog, for the labels of suggested shared packages.
  packages: StoragePackage[];
  // Called once a download was queued (the catalog shows the new packages).
  onImported: () => void;
  // Passed to the download dialog so tests can replace the poll wait.
  sleep?: AbortableSleep;
}>;

function useGitHubSources(api: GitHubSourcesSectionProps['api'], serverId: string, t: Translation) {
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
  useEffect(() => {
    void load();
  }, [load]);
  return { sources, error, setError, load };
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

function SourcesTable({
  sources,
  onDownload,
  onRemove,
  t,
}: Readonly<{
  sources: GitHubSource[];
  onDownload: (s: GitHubSource) => void;
  onRemove: (s: GitHubSource) => void;
  t: Translation;
}>) {
  return (
    <Table size="small" aria-label={t.githubSourcesTitle}>
      <TableHead>
        <TableRow>
          <TableCell>{t.githubColRepo}</TableCell>
          <TableCell>{t.githubColAdded}</TableCell>
          <TableCell>{t.storageColActions}</TableCell>
        </TableRow>
      </TableHead>
      <TableBody>
        {sources.map((s) => (
          <TableRow key={s.id}>
            <TableCell sx={{ wordBreak: 'break-all' }}>{s.repo}</TableCell>
            <TableCell>{formatDate(s.created_at, '')}</TableCell>
            <TableCell>
              <Stack direction="row" spacing={1}>
                <Button size="small" variant="contained" onClick={() => onDownload(s)}>
                  {t.githubSourceDownload}
                </Button>
                <Button size="small" color="error" onClick={() => onRemove(s)}>
                  {t.githubSourceRemove}
                </Button>
              </Stack>
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}

// The GitHub release sources of a storage server (shown to managers on an
// agent that declares storage_github): add and remove a repository, and
// download assets of its releases into the catalog.
export function GitHubSourcesSection({
  t,
  api,
  serverId,
  status,
  packages,
  onImported,
  sleep,
}: GitHubSourcesSectionProps) {
  const { sources, error, setError, load } = useGitHubSources(api, serverId, t);
  // The repository of the download dialog; kept while it closes.
  const [downloadRepo, setDownloadRepo] = useState('');
  const [downloadOpen, setDownloadOpen] = useState(false);
  const [removing, setRemoving] = useState<GitHubSource | null>(null);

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
            onDownload={(s) => {
              setDownloadRepo(s.repo);
              setDownloadOpen(true);
            }}
            onRemove={setRemoving}
            t={t}
          />
        )}
      </Panel>
      <GitHubImportDialog
        serverId={serverId}
        repo={downloadRepo}
        status={status}
        packages={packages}
        open={downloadOpen}
        onClose={() => setDownloadOpen(false)}
        onDone={onImported}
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
