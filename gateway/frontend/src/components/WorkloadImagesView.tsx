// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Box, Button, Chip, Stack, Typography } from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import UploadIcon from '@mui/icons-material/Upload';
import VisibilityIcon from '@mui/icons-material/Visibility';
import type { WorkloadImage, WorkloadImageDetail, WorkloadImageVersion } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatDate } from './shared/format';
import { formatBytes } from './shared/formatBytes';
import { IconAction } from './shared/IconAction';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { PageTitle } from './shared/PageTitle';
import { Panel } from './shared/Panel';
import { StatusChip } from './shared/StatusChip';
import { useToast } from './shared/ToastProvider';
import { useResource } from './shared/useResource';
import {
  WorkloadImageUploadDialog,
  type WorkloadImageUploadDialogProps,
} from './WorkloadImageUploadDialog';

export type WorkloadImagesApi = Pick<PortalApi, 'listWorkloadImages' | 'getWorkloadImage'> &
  WorkloadImageUploadDialogProps['api'];

// The first 12 hex digits of an index digest (sha256:<hex>); '' when none.
export function shortIndexDigest(digest: string): string {
  const hex = digest.startsWith('sha256:') ? digest.slice('sha256:'.length) : digest;
  return hex.slice(0, 12);
}

function stateBadge(state: string) {
  if (state === 'ready') return 'active';
  if (state === 'failed') return 'error';
  return 'standby';
}

function originLabel(t: Translation, origin: string): string {
  if (origin === 'upload') return t.workloadImageOriginUpload;
  if (origin === 'reference_build') return t.workloadImageOriginBuild;
  return origin;
}

function VersionCard({
  t,
  version,
  onCopy,
}: Readonly<{
  t: Translation;
  version: WorkloadImageVersion;
  onCopy: (reference: string) => void;
}>) {
  const { image } = version;
  const hasMeta = version.reference !== '';
  const label = image.version_label;
  return (
    <Box
      component="article"
      aria-label={version.version}
      sx={{ border: 1, borderColor: 'divider', borderRadius: 1, p: 2, mb: 2 }}
    >
      <Stack direction="row" spacing={1} sx={{ alignItems: 'center', flexWrap: 'wrap' }}>
        <Typography variant="subtitle1" component="h3">
          {version.version}
        </Typography>
        {hasMeta && label && label !== version.version && (
          <Chip size="small" label={`${t.workloadImageLabelLabel}: ${label}`} />
        )}
        {hasMeta && (
          <Chip
            size="small"
            variant="outlined"
            label={`${t.workloadImageOriginLabel}: ${originLabel(t, image.origin)}`}
          />
        )}
        <Typography variant="caption" color="text.secondary">
          {formatDate(version.created_at, '')}
        </Typography>
      </Stack>
      {hasMeta ? (
        <Stack direction="row" sx={{ alignItems: 'center', mt: 1 }}>
          <Box component="code" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>
            {version.reference}
          </Box>
          <IconAction
            label={t.workloadImageCopyReference}
            icon={<ContentCopyIcon fontSize="small" />}
            onClick={() => onCopy(version.reference)}
          />
        </Stack>
      ) : (
        <Typography variant="body2" color="text.secondary" sx={{ mt: 1 }}>
          {t.workloadImageVersionPending}
        </Typography>
      )}
      {image.platforms.length > 0 && (
        <Box sx={{ mt: 1 }}>
          <Typography variant="caption" color="text.secondary">
            {t.workloadImagePlatformsLabel}
          </Typography>
          {image.platforms.map((p) => (
            <Typography key={p.manifest_digest} variant="body2">
              {`${p.platform}: ${formatBytes(p.bytes)}, ${t.workloadImageLayers(p.layers)}`}
            </Typography>
          ))}
        </Box>
      )}
      <Box sx={{ mt: 1 }}>
        <Typography variant="caption" color="text.secondary">
          {t.workloadImageStorageLabel}
        </Typography>
        <Stack direction="row" spacing={1} sx={{ flexWrap: 'wrap' }}>
          {version.storage.map((c) => (
            <Stack key={c.package_id} direction="row" spacing={0.5} sx={{ alignItems: 'center' }}>
              <Typography variant="body2">{c.server_name}</Typography>
              <StatusChip status={stateBadge(c.state)} label={c.state} />
            </Stack>
          ))}
        </Stack>
      </Box>
      <Box sx={{ mt: 1 }}>
        <Typography variant="caption" color="text.secondary">
          {t.workloadImageUsedByLabel}
        </Typography>
        {version.used_by.length === 0 ? (
          <Typography variant="body2">{t.workloadImageNotUsed}</Typography>
        ) : (
          version.used_by.map((u) => (
            <Typography key={u.container_id} variant="body2">
              {`${u.name} (${u.server_name})`}
            </Typography>
          ))
        )}
      </Box>
    </Box>
  );
}

function ImageDetail({
  t,
  api,
  name,
  onBack,
}: Readonly<{ t: Translation; api: WorkloadImagesApi; name: string; onBack: () => void }>) {
  const { showSuccess, showError } = useToast();
  const { data, error } = useResource<WorkloadImageDetail>(
    () => api.getWorkloadImage(name),
    [api, name, t],
    t,
  );
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);

  async function copy(reference: string) {
    try {
      await navigator.clipboard.writeText(reference);
      showSuccess(t.copied);
    } catch {
      // No clipboard access (insecure context): the reference stays visible to copy by hand.
    }
  }

  return (
    <Panel
      titleId="workload-image-detail-heading"
      title={t.workloadImageDetailTitle(name)}
      actions={
        <Button size="small" type="button" onClick={onBack}>
          {t.workloadImagesBack}
        </Button>
      }
    >
      {data && data.versions.length === 0 && (
        <Typography variant="body2">{t.workloadImageNoVersions}</Typography>
      )}
      {data?.versions.map((v) => (
        <VersionCard key={v.version} t={t} version={v} onCopy={(r) => void copy(r)} />
      ))}
    </Panel>
  );
}

// The Workload images catalog: the images on the storage servers, merged by
// name, with a detail panel per image and the upload dialog.
export function WorkloadImagesView({
  t,
  api,
  uploadFetcher,
  uploadSleep,
  pollSleep,
}: Readonly<{
  t: Translation;
  api: WorkloadImagesApi;
  uploadFetcher?: WorkloadImageUploadDialogProps['fetcher'];
  uploadSleep?: WorkloadImageUploadDialogProps['sleep'];
  pollSleep?: WorkloadImageUploadDialogProps['pollSleep'];
}>) {
  const { showError } = useToast();
  const { data, error, reload, loading } = useResource(() => api.listWorkloadImages(), [api, t], t);
  const images = data ?? [];
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);
  const [selected, setSelected] = useState<string | null>(null);
  const [uploadOpen, setUploadOpen] = useState(false);

  const columns: ListColumn<WorkloadImage>[] = [
    {
      id: 'name',
      label: t.workloadImagesColImage,
      value: (r) => r.name,
      render: (r) => (
        <Button size="small" type="button" onClick={() => setSelected(r.name)}>
          {r.name}
        </Button>
      ),
    },
    {
      id: 'latest',
      label: t.workloadImagesColLatest,
      value: (r) => r.latest_version,
      render: (r) => {
        if (!r.latest_version) return t.workloadImagesNoLatest;
        const digest = shortIndexDigest(r.latest_index_digest);
        return (
          <>
            {r.latest_version}
            {digest && (
              <Box component="span" sx={{ fontFamily: 'monospace', ml: 1 }}>
                {digest}
              </Box>
            )}
          </>
        );
      },
    },
    {
      id: 'platforms',
      label: t.workloadImagesColPlatforms,
      value: (r) => r.platforms.join(', '),
    },
    {
      id: 'in_use',
      label: t.workloadImagesColInUse,
      value: (r) => String(r.in_use),
      numeric: true,
    },
    {
      id: 'versions',
      label: t.workloadImagesColVersions,
      value: (r) => String(r.versions),
      numeric: true,
    },
  ];

  return (
    <>
      <PageTitle title={t.workloadImages} subtitle={t.workloadImagesIntro} />
      <Panel
        titleId="workload-images-heading"
        title={t.workloadImagesListTitle}
        actions={
          <Button
            variant="contained"
            size="small"
            startIcon={<UploadIcon />}
            type="button"
            onClick={() => setUploadOpen(true)}
          >
            {t.workloadImageUploadAction}
          </Button>
        }
      >
        <ListTable
          rows={images}
          columns={columns}
          rowKey={(r) => r.name}
          actions={(r) => [
            {
              key: 'open',
              label: t.workloadImagesOpen,
              icon: <VisibilityIcon fontSize="small" />,
              onClick: () => setSelected(r.name),
            },
          ]}
          storageKey="op.workloadImages"
          labels={listTableLabels(t, { empty: t.workloadImagesEmpty })}
          loading={loading && data === null}
        />
      </Panel>
      {selected && (
        <Box sx={{ mt: 3 }}>
          <ImageDetail
            key={selected}
            t={t}
            api={api}
            name={selected}
            onBack={() => setSelected(null)}
          />
        </Box>
      )}
      <WorkloadImageUploadDialog
        open={uploadOpen}
        onClose={() => setUploadOpen(false)}
        onDone={() => void reload()}
        t={t}
        api={api}
        fetcher={uploadFetcher}
        sleep={uploadSleep}
        pollSleep={pollSleep}
      />
    </>
  );
}
