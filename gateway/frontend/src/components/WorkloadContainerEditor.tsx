// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Alert, Box, Button, FormHelperText, Typography } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import type {
  PortalServer,
  WorkloadContainer,
  WorkloadContainerMode,
  WorkloadContainerRequest,
  WorkloadContainerType,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';
import { formatPortalError } from './shared/format';
import {
  WorkloadContainerSecrets,
  duplicateNames,
  duplicateSecretNames,
  initialSecretRows,
  nextRowKey,
  rowActionLabel,
  secretChanges,
  type SecretRow,
} from './WorkloadContainerSecrets';

export type WorkloadContainerEditorApi = Pick<
  PortalApi,
  | 'listWorkloadServers'
  | 'createWorkloadContainer'
  | 'updateWorkloadContainer'
  | 'setWorkloadContainerSecrets'
>;

type EnvRow = { key: number; name: string; value: string };

// The create defaults; the backend fills 0 timeouts with the same values.
const DEFAULT_MEMORY_MB = 512;
const DEFAULT_IDLE_SECONDS = 600;
const DEFAULT_STARTUP_SECONDS = 120;

// A workload server can run containers when the operator enabled its Docker kind.
function dockerEnabled(server: PortalServer): boolean {
  return (server.workload?.kinds ?? []).some((k) => k.kind === 'docker' && k.enabled);
}

// An optional whole-number field: empty is null.
function optionalNumber(value: string): number | null {
  return value.trim() === '' ? null : Number(value);
}

function modeHelp(t: Translation, mode: WorkloadContainerMode): string {
  switch (mode) {
    case 'on_demand':
      return t.workloadContainerModeOnDemandHelp;
    case 'pinned':
      return t.workloadContainerModePinnedHelp;
    case 'manual':
      return t.workloadContainerModeManualHelp;
  }
}

// Create/edit form of one container definition. Saving clears the removed
// secrets, writes the definition and then sets the typed secrets: a name can
// move between the secrets and the plain env in one save without the backend
// seeing it in both. A container created before a failed secrets call is
// reported via onCreated and updated (not created again) on the next save.
export function WorkloadContainerEditor({
  t,
  api,
  container,
  onCreated,
  onDone,
  onCancel,
}: Readonly<{
  t: Translation;
  api: WorkloadContainerEditorApi;
  // null on the create form.
  container: WorkloadContainer | null;
  onCreated?: (created: WorkloadContainer) => void;
  onDone: () => void;
  onCancel: () => void;
}>) {
  const [savedId, setSavedId] = useState(container?.id ?? '');
  const [servers, setServers] = useState<PortalServer[] | null>(null);
  const [slug, setSlug] = useState(container?.slug ?? '');
  const [name, setName] = useState(container?.name ?? '');
  const [serverId, setServerId] = useState(container?.server_id ?? '');
  const [image, setImage] = useState(container?.image ?? '');
  const [port, setPort] = useState(container?.port == null ? '' : String(container.port));
  const [healthPath, setHealthPath] = useState(container?.health_path ?? '');
  const [args, setArgs] = useState((container?.args ?? []).join('\n'));
  const [env, setEnv] = useState<EnvRow[]>(() =>
    Object.entries(container?.env ?? {}).map(([k, v]) => ({
      key: nextRowKey(),
      name: k,
      value: v,
    })),
  );
  const [secrets, setSecrets] = useState<SecretRow[]>(() =>
    initialSecretRows(container?.secret_names ?? []),
  );
  const [memory, setMemory] = useState(String(container?.memory_mb ?? DEFAULT_MEMORY_MB));
  const [cpu, setCpu] = useState(container?.cpu_millis == null ? '' : String(container.cpu_millis));
  const [workloadType, setWorkloadType] = useState<WorkloadContainerType>(
    container?.workload_type ?? 'generic',
  );
  const [mode, setMode] = useState<WorkloadContainerMode>(container?.mode ?? 'on_demand');
  const [idle, setIdle] = useState(String(container?.idle_timeout_seconds ?? DEFAULT_IDLE_SECONDS));
  const [startup, setStartup] = useState(
    String(container?.startup_timeout_seconds ?? DEFAULT_STARTUP_SECONDS),
  );
  const [registryUser, setRegistryUser] = useState('');
  const [registryToken, setRegistryToken] = useState('');
  const [registryCleared, setRegistryCleared] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  useEffect(() => {
    let live = true;
    api.listWorkloadServers().then(
      (r) => {
        if (live) setServers(r.data);
      },
      (err: unknown) => {
        if (!live) return;
        setServers([]);
        setError(formatPortalError(err, t));
      },
    );
    return () => {
      live = false;
    };
  }, [api, t]);

  const dockerServers = (servers ?? []).filter(dockerEnabled);
  // Keep the edited container's server selectable even when its Docker kind was
  // switched off since (the list shows why it does not run).
  const serverOptions: { id: string; name: string }[] = dockerServers.map((s) => ({
    id: s.id,
    name: s.name,
  }));
  if (container && !serverOptions.some((s) => s.id === container.server_id)) {
    serverOptions.push({ id: container.server_id, name: container.server_name });
  }
  const noServers = servers !== null && serverOptions.length === 0;
  const registryStored = Boolean(container?.registry_auth_set) && !registryCleared;
  // The agent refuses a pull credential without both parts, so the form does too.
  const registryPartial =
    !registryCleared && (registryUser.trim() === '') !== (registryToken === '');
  const envDups = duplicateNames(env.map((r) => r.name));
  const secretDups = duplicateSecretNames(secrets);

  function request(): WorkloadContainerRequest {
    const envMap: Record<string, string> = {};
    for (const row of env) {
      const key = row.name.trim();
      if (key !== '') envMap[key] = row.value;
    }
    const body: WorkloadContainerRequest = {
      ...(savedId ? {} : { slug: slug.trim() }),
      name: name.trim(),
      server_id: serverId,
      image: image.trim(),
      port: optionalNumber(port),
      health_path: healthPath.trim(),
      args: args.split(/\r?\n/).filter((line) => line !== ''),
      env: envMap,
      memory_mb: Number(memory),
      cpu_millis: optionalNumber(cpu),
      mode,
      workload_type: workloadType,
      idle_timeout_seconds: Number(idle),
      startup_timeout_seconds: Number(startup),
    };
    // registry_auth: omitted keeps the stored credential, "" clears it, else the
    // agent's pull credential {"username","password"} as one JSON string.
    if (registryCleared) {
      body.registry_auth = '';
    } else if (registryUser.trim() !== '' && registryToken !== '') {
      body.registry_auth = JSON.stringify({
        username: registryUser.trim(),
        password: registryToken,
      });
    }
    return body;
  }

  async function save() {
    setBusy(true);
    setError('');
    const { set, clear } = secretChanges(secrets);
    let definitionSaved = false;
    try {
      let id = savedId;
      if (id) {
        // Clears first: a name moving from the secrets to the plain env must be
        // gone before the definition carrying it as a variable is written.
        if (clear.length > 0) {
          await api.setWorkloadContainerSecrets(id, {}, clear);
          setSecrets((rows) => rows.filter((r) => !(r.stored && r.cleared)));
        }
        await api.updateWorkloadContainer(id, request());
      } else {
        const created = await api.createWorkloadContainer(request());
        id = created.id;
        setSavedId(id);
        onCreated?.(created);
      }
      definitionSaved = true;
      // Sets last: a name moving from the env to the secrets is no plain
      // variable any more by now.
      if (Object.keys(set).length > 0) {
        await api.setWorkloadContainerSecrets(id, set, []);
      }
      onDone();
    } catch (err) {
      const msg = formatPortalError(err, t);
      setError(definitionSaved ? t.workloadContainerSecretsNotSaved(msg) : msg);
    } finally {
      setBusy(false);
    }
  }

  const updateEnv = (index: number, patch: Partial<EnvRow>) =>
    setEnv((rows) => rows.map((row, i) => (i === index ? { ...row, ...patch } : row)));

  return (
    <Box sx={{ display: 'grid', gap: 2 }}>
      {!savedId && (
        <Field
          id="workload-container-slug"
          label={t.workloadContainerSlugLabel}
          value={slug}
          onChange={(e) => setSlug(e.target.value)}
          helperText={t.workloadContainerSlugHelp}
          required
        />
      )}
      <Field
        id="workload-container-name"
        label={t.workloadContainerNameLabel}
        value={name}
        onChange={(e) => setName(e.target.value)}
      />
      <Box>
        <SelectField
          id="workload-container-server"
          label={t.workloadContainerServerLabel}
          value={serverId}
          onChange={(e) => setServerId(e.target.value)}
          disabled={noServers}
          fullWidth
        >
          {serverOptions.map((s) => (
            <option key={s.id} value={s.id}>
              {s.name}
            </option>
          ))}
        </SelectField>
        {noServers && <FormHelperText>{t.workloadContainerNoDockerServers}</FormHelperText>}
      </Box>
      <Field
        id="workload-container-image"
        label={t.workloadContainerImageLabel}
        value={image}
        onChange={(e) => setImage(e.target.value)}
        helperText={t.workloadContainerImageHelp}
        required
      />
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <SelectField
          id="workload-container-type"
          label={t.workloadContainerTypeLabel}
          value={workloadType}
          onChange={(e) => setWorkloadType(e.target.value === 'mcp' ? 'mcp' : 'generic')}
          helperText={
            container?.workload_type === 'mcp'
              ? `${t.workloadContainerTypeHelp} ${t.workloadContainerTypeLockedHelp}`
              : t.workloadContainerTypeHelp
          }
        >
          <option value="generic">{t.workloadContainerTypeGeneric}</option>
          <option value="mcp">{t.workloadContainerTypeMcp}</option>
        </SelectField>
        <Field
          id="workload-container-port"
          type="number"
          label={t.workloadContainerPortLabel}
          value={port}
          onChange={(e) => setPort(e.target.value)}
          helperText={t.workloadContainerPortHelp}
          inputProps={{ min: 1, max: 65535, step: 1 }}
        />
        <Field
          id="workload-container-health-path"
          label={t.workloadContainerHealthPathLabel}
          value={healthPath}
          onChange={(e) => setHealthPath(e.target.value)}
        />
      </Box>
      <Field
        id="workload-container-args"
        label={t.workloadContainerArgsLabel}
        value={args}
        onChange={(e) => setArgs(e.target.value)}
        helperText={t.workloadContainerArgsHelp}
        multiline
        minRows={2}
      />

      <Box sx={{ display: 'grid', gap: 1 }}>
        <Typography variant="subtitle2">{t.workloadContainerEnvLabel}</Typography>
        {env.map((row, index) => (
          <Box
            key={row.key}
            data-testid={`workload-env-${index}`}
            sx={{ display: 'flex', gap: 1, alignItems: 'center', flexWrap: 'wrap' }}
          >
            <Field
              id={`workload-env-name-${index}`}
              size="small"
              label={t.workloadContainerEnvNameLabel}
              value={row.name}
              onChange={(e) => updateEnv(index, { name: e.target.value })}
              sx={{ minWidth: 160 }}
            />
            <Field
              id={`workload-env-value-${index}`}
              size="small"
              label={t.workloadContainerEnvValueLabel}
              value={row.value}
              onChange={(e) => updateEnv(index, { value: e.target.value })}
              sx={{ flex: 1, minWidth: 220 }}
            />
            <Button
              type="button"
              size="small"
              color="secondary"
              aria-label={rowActionLabel(t.workloadContainerEnvRemove, row.name)}
              onClick={() => setEnv((rows) => rows.filter((_, i) => i !== index))}
            >
              {t.workloadContainerEnvRemove}
            </Button>
          </Box>
        ))}
        {envDups.length > 0 && (
          <FormHelperText error>
            {t.workloadContainerDuplicateNames(envDups.join(', '))}
          </FormHelperText>
        )}
        <Box>
          <Button
            type="button"
            size="small"
            startIcon={<AddIcon />}
            onClick={() => setEnv((rows) => [...rows, { key: nextRowKey(), name: '', value: '' }])}
          >
            {t.workloadContainerEnvAdd}
          </Button>
        </Box>
      </Box>

      <WorkloadContainerSecrets t={t} rows={secrets} onChange={setSecrets} />

      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <Field
          id="workload-container-memory"
          type="number"
          label={t.workloadContainerMemoryLabel}
          value={memory}
          onChange={(e) => setMemory(e.target.value)}
          inputProps={{ min: 16, step: 1 }}
        />
        <Field
          id="workload-container-cpu"
          type="number"
          label={t.workloadContainerCpuLabel}
          value={cpu}
          onChange={(e) => setCpu(e.target.value)}
          helperText={t.workloadContainerCpuHelp}
          inputProps={{ min: 1, step: 1 }}
        />
      </Box>
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <SelectField
          id="workload-container-mode"
          label={t.workloadContainerModeLabel}
          value={mode}
          onChange={(e) => setMode(e.target.value as WorkloadContainerMode)}
          helperText={modeHelp(t, mode)}
        >
          <option value="on_demand">{t.workloadContainerModeOnDemand}</option>
          <option value="pinned">{t.workloadContainerModePinned}</option>
          <option value="manual">{t.workloadContainerModeManual}</option>
        </SelectField>
        {mode === 'on_demand' && (
          <Field
            id="workload-container-idle-timeout"
            type="number"
            label={t.workloadContainerIdleTimeoutLabel}
            value={idle}
            onChange={(e) => setIdle(e.target.value)}
            inputProps={{ min: 0, step: 1 }}
          />
        )}
        <Field
          id="workload-container-startup-timeout"
          type="number"
          label={t.workloadContainerStartupTimeoutLabel}
          value={startup}
          onChange={(e) => setStartup(e.target.value)}
          inputProps={{ min: 0, max: 3600, step: 1 }}
        />
      </Box>

      <Box sx={{ display: 'grid', gap: 1 }}>
        <Typography variant="subtitle2">
          {t.workloadContainerRegistryAuthLabel}
          {registryStored ? ` · ${t.workloadContainerRegistryAuthSet}` : ''}
        </Typography>
        {registryCleared ? (
          <Typography variant="body2" color="text.secondary">
            {t.workloadContainerRegistryAuthCleared}
          </Typography>
        ) : (
          <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
            <Field
              id="workload-container-registry-user"
              label={t.workloadContainerRegistryUserLabel}
              value={registryUser}
              autoComplete="off"
              onChange={(e) => setRegistryUser(e.target.value)}
            />
            <Field
              id="workload-container-registry-token"
              type="password"
              label={t.workloadContainerRegistryTokenLabel}
              value={registryToken}
              autoComplete="new-password"
              onChange={(e) => setRegistryToken(e.target.value)}
            />
          </Box>
        )}
        {registryPartial ? (
          <FormHelperText error sx={{ mt: 0 }}>
            {t.workloadContainerRegistryAuthPartial}
          </FormHelperText>
        ) : (
          <FormHelperText sx={{ mt: 0 }}>{t.workloadContainerRegistryAuthHelp}</FormHelperText>
        )}
        {container?.registry_auth_set && (
          <Box>
            <Button
              type="button"
              size="small"
              color="secondary"
              onClick={() => {
                setRegistryCleared((cur) => !cur);
                setRegistryUser('');
                setRegistryToken('');
              }}
            >
              {registryCleared
                ? t.workloadContainerSecretUndoClear
                : t.workloadContainerRegistryAuthClear}
            </Button>
          </Box>
        )}
      </Box>

      {error && <Alert severity="error">{error}</Alert>}
      <Box sx={{ display: 'flex', gap: 1 }}>
        <Button
          type="button"
          variant="contained"
          disabled={
            busy ||
            noServers ||
            serverId === '' ||
            registryPartial ||
            envDups.length > 0 ||
            secretDups.length > 0
          }
          onClick={() => void save()}
        >
          {t.save}
        </Button>
        <Button type="button" variant="outlined" onClick={onCancel} disabled={busy}>
          {t.cancel}
        </Button>
      </Box>
    </Box>
  );
}
