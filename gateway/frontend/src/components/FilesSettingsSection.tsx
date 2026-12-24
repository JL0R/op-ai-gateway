// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import {
  Box,
  Button,
  Checkbox,
  FormControlLabel,
  FormHelperText,
  Stack,
  Typography,
} from '@mui/material';
import type { PortalServer, SystemSettings } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';
import { formatPortalError } from './shared/format';
import { bytesToGibInput, gibToBytes } from './shared/quotaGiB';
import { useToast } from './shared/ToastProvider';
import { AdminFileAreasTable } from './AdminFileAreasTable';

type FilesSettingsApi = Pick<
  PortalApi,
  'updateSystemSettings' | 'listStorageServers' | 'listAdminAreas' | 'setAdminAreaQuota'
>;

// The files module inside the Storage panel: the sub-switch (needs storage), the
// storage server new areas are placed on, the quotas of a new user area and of a
// new project area and the admin list of every area. It saves its settings itself.
export function FilesSettingsSection({
  t,
  api,
  settings,
  storageEnabled,
  onSaved,
}: Readonly<{
  t: Translation;
  api: FilesSettingsApi;
  settings: SystemSettings | null;
  // The storage master as the page currently shows it (including an unsaved flip).
  storageEnabled: boolean;
  onSaved: (updated: SystemSettings) => void;
}>) {
  const { showError, showSuccess } = useToast();
  const [servers, setServers] = useState<PortalServer[]>([]);
  const [pendingEnabled, setPendingEnabled] = useState<boolean | null>(null);
  const [pendingServer, setPendingServer] = useState<string | null>(null);
  const [pendingQuota, setPendingQuota] = useState<string | null>(null);
  const [pendingProjectQuota, setPendingProjectQuota] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  // The server list route sits behind the storage module and answers 409
  // storage.module_disabled while storage is off (the stored switch, not an unsaved
  // flip). So the list is read only while storage is stored as on, and read again
  // when it turns on; while it is off the list is empty and nothing is reported.
  const storageStored = settings?.storage_enabled ?? false;
  useEffect(() => {
    if (!storageStored) {
      setServers([]);
      return;
    }
    let live = true;
    api
      .listStorageServers()
      .then((res) => {
        if (live) setServers(res.data);
      })
      .catch((err: unknown) => {
        if (live) showError(formatPortalError(err, t));
      });
    return () => {
      live = false;
    };
    // The list follows the stored storage switch only, like the other settings
    // sub-panels read theirs once.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [storageStored]);

  const storedBytes = settings?.files_user_area_quota_bytes ?? 0;
  const enabled = pendingEnabled ?? settings?.files_enabled ?? false;
  const defaultServer = pendingServer ?? settings?.files_default_storage_server ?? '';
  const quotaInput = pendingQuota ?? bytesToGibInput(storedBytes);
  // An untouched field sends the stored bytes back as they are (a quota that is not
  // a whole GiB survives); an edited one must be a whole GiB count.
  const quotaBytes = pendingQuota === null ? storedBytes : gibToBytes(pendingQuota);

  const storedProjectBytes = settings?.files_project_area_quota_bytes ?? 0;
  const projectQuotaInput = pendingProjectQuota ?? bytesToGibInput(storedProjectBytes);
  const projectQuotaBytes =
    pendingProjectQuota === null ? storedProjectBytes : gibToBytes(pendingProjectQuota);

  const allowed = servers.filter((s) => s.files_allowed);
  const known = allowed.some((s) => s.id === defaultServer);

  async function save() {
    if (quotaBytes === null || projectQuotaBytes === null) return;
    setBusy(true);
    try {
      // The default server is sent only when the admin picked one: the backend
      // validates it when it changes (or when files is being enabled), so a stored
      // default that is no longer eligible never blocks switching files off or
      // changing the quota.
      const updated = await api.updateSystemSettings({
        files_enabled: enabled,
        ...(pendingServer === null ? {} : { files_default_storage_server: pendingServer }),
        files_user_area_quota_bytes: quotaBytes,
        files_project_area_quota_bytes: projectQuotaBytes,
      });
      setPendingEnabled(null);
      setPendingServer(null);
      setPendingQuota(null);
      setPendingProjectQuota(null);
      showSuccess(t.systemSaved);
      onSaved(updated);
    } catch (err) {
      showError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Stack spacing={2} component="section" aria-labelledby="system-files-heading">
      <Typography component="h3" id="system-files-heading" variant="subtitle1">
        {t.filesSettingsTitle}
      </Typography>
      <Box>
        <FormControlLabel
          control={
            <Checkbox
              checked={enabled}
              disabled={!storageEnabled}
              onChange={(e) => setPendingEnabled(e.target.checked)}
            />
          }
          label={t.filesEnabledLabel}
        />
        <FormHelperText sx={{ ml: 0, mt: 0.25 }}>{t.filesEnabledNote}</FormHelperText>
      </Box>
      <SelectField
        id="system-files-default-server"
        label={t.filesDefaultServerLabel}
        value={defaultServer}
        onChange={(e) => setPendingServer(e.target.value)}
        helperText={t.filesDefaultServerNote}
      >
        <option value="">{t.filesDefaultServerNone}</option>
        {defaultServer !== '' && !known && <option value={defaultServer}>{defaultServer}</option>}
        {allowed.map((s) => (
          <option value={s.id} key={s.id}>
            {s.name}
          </option>
        ))}
      </SelectField>
      <Field
        id="system-files-quota"
        label={t.filesUserQuotaLabel}
        value={quotaInput}
        onChange={(e) => setPendingQuota(e.target.value)}
        error={quotaBytes === null}
        helperText={quotaBytes === null ? t.filesQuotaInvalid : t.filesQuotaNote}
      />
      <Field
        id="system-files-project-quota"
        label={t.filesProjectQuotaLabel}
        value={projectQuotaInput}
        onChange={(e) => setPendingProjectQuota(e.target.value)}
        error={projectQuotaBytes === null}
        helperText={projectQuotaBytes === null ? t.filesQuotaInvalid : t.filesProjectQuotaNote}
      />
      <Box>
        <Button
          variant="contained"
          disabled={busy || quotaBytes === null || projectQuotaBytes === null}
          onClick={save}
        >
          {t.filesSaveLabel}
        </Button>
      </Box>
      <Typography component="h4" variant="subtitle2">
        {t.filesAreasTitle}
      </Typography>
      <AdminFileAreasTable t={t} api={api} />
    </Stack>
  );
}
