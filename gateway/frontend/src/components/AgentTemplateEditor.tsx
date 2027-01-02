// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import { Alert, Box, Button, Checkbox, FormControlLabel, FormHelperText } from '@mui/material';
import {
  IMAGE_REGISTRY_HOST,
  type AgentApproval,
  type AgentServerRef,
  type AgentSyncMode,
  type AgentTemplate,
  type AgentTemplateRequest,
  type PortalServer,
  type WorkloadIsolation,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { ConfirmDialog } from './shared/ConfirmDialog';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';
import { formatPortalError } from './shared/format';
import { vmVcpus } from './shared/workloadContainerLabels';
import {
  WorkloadImageEditorSection,
  useWorkloadImageChoices,
  type WorkloadImageEditorApi,
} from './WorkloadImageEditorSection';
import { latestChoiceVersion } from './WorkloadImagePicker';
import {
  WorkloadEnvRows,
  duplicateEnvNames,
  envMapFromRows,
  envRowsFromMap,
  type EnvRow,
} from './WorkloadEnvRows';

export type AgentTemplateEditorApi = Pick<
  PortalApi,
  'createAgentTemplate' | 'updateAgentTemplate' | 'listWorkloadServers' | 'myAgentServers'
> &
  WorkloadImageEditorApi;

// The catalog image a new template starts on, with auto-update on.
const DEFAULT_CATALOG_IMAGE = 'agent-codex';

// The create defaults (the backend fills a zero with the same values).
const DEFAULT_MEMORY_MB = 1024;
const DEFAULT_STARTUP_SECONDS = 120;
const SLUG_RE = /^[a-z0-9-]{2,63}$/;
// A path segment under /api/portal/agents that a slug must not shadow.
const RESERVED_SLUGS: ReadonlySet<string> = new Set(['sessions']);

export function agentSlugValid(slug: string): boolean {
  return SLUG_RE.test(slug) && !RESERVED_SLUGS.has(slug);
}

// A whole number in [lo, hi] written as plain digits.
function wholeInRange(text: string, lo: number, hi: number): boolean {
  if (!/^\d+$/.test(text.trim())) return false;
  const n = Number(text);
  return n >= lo && n <= hi;
}

function optionalNumber(value: string): number | null {
  return value.trim() === '' ? null : Number(value);
}

function lines(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter((l) => l !== '');
}

// A workload server can run a template when its Docker or its VM kind is enabled.
function runsDefinitions(server: PortalServer): boolean {
  return (server.workload?.kinds ?? []).some(
    (k) => (k.kind === 'docker' || k.kind === 'vm') && k.enabled,
  );
}

// Whether the draft changes a field of the container's spec hash (the gateway's
// workloadSpecHash: server, image, args, env, memory, cpu): such a change drops the
// live instances (the sessions end instance_lost). Timeouts, the registry
// credential, names and mode do not recreate a container, so they do not count.
export function containerSpecChanged(
  template: AgentTemplate,
  draft: {
    serverId: string;
    image: string;
    args: string[];
    env: Record<string, string>;
    memoryMb: number;
    cpuMillis: number | null;
    isolation?: WorkloadIsolation;
  },
): boolean {
  const c = template.container;
  if (!c) return false;
  // Keys are unique, so ordering the entries by key orders them fully.
  const sorted = (m: Record<string, string>) =>
    JSON.stringify(Object.entries(m).sort(([a], [b]) => a.localeCompare(b)));
  return (
    draft.serverId !== c.server_id ||
    draft.image !== c.image ||
    JSON.stringify(draft.args) !== JSON.stringify(c.args) ||
    sorted(draft.env) !== sorted(c.env) ||
    draft.memoryMb !== c.memory_mb ||
    draft.cpuMillis !== c.cpu_millis ||
    (draft.isolation !== undefined && draft.isolation !== c.isolation)
  );
}

// The server choices: the loaded list plus the template's current server when the
// list lacks it (it lost docker or the opt-in), so the form still shows it.
function serverOptionsWith(
  servers: AgentServerRef[] | null,
  container: AgentTemplate['container'],
): AgentServerRef[] {
  const options = [...(servers ?? [])];
  if (container && !options.some((s) => s.id === container.server_id)) {
    options.push({ id: container.server_id, name: container.server_name });
  }
  return options;
}

// Whether every number field of the form is a whole number in its range (cpu may
// stay empty).
function draftNumbersValid(n: {
  maxSessions: string;
  idle: string;
  maxSeconds: string;
  approvalWait: string;
  taskWait: string;
  memory: string;
  startup: string;
  cpu: string;
  syncInterval: string;
  workspaceUid: string;
  workspaceGid: string;
}): boolean {
  return (
    wholeInRange(n.syncInterval, 5, 86400) &&
    wholeInRange(n.workspaceUid, 0, 2147483647) &&
    wholeInRange(n.workspaceGid, 0, 2147483647) &&
    wholeInRange(n.maxSessions, 1, 200) &&
    wholeInRange(n.idle, 1, 7 * 24 * 3600) &&
    wholeInRange(n.maxSeconds, 60, 30 * 24 * 3600) &&
    wholeInRange(n.approvalWait, 60, 3500) &&
    wholeInRange(n.taskWait, 1, 86400) &&
    wholeInRange(n.memory, 16, 1 << 30) &&
    wholeInRange(n.startup, 0, 3600) &&
    (n.cpu.trim() === '' || wholeInRange(n.cpu, 1, 1 << 30))
  );
}

// The container paths a state directory may not be or lie below: the workspace holds the file
// roots, the rest belong to the kernel (mirrors reservedStateDir in service_agent_templates.go).
const RESERVED_STATE_DIRS = ['/workspace', '/proc', '/sys', '/dev'];

// A state directory is empty (none) or an absolute, clean container path outside the reserved
// ones.
function stateDirValid(dir: string): boolean {
  const d = dir.trim();
  if (d === '') return true;
  if (!d.startsWith('/') || d === '/' || d.endsWith('/') || d.includes('\\')) return false;
  if (RESERVED_STATE_DIRS.some((r) => d === r || d.startsWith(r + '/'))) return false;
  return !d
    .slice(1)
    .split('/')
    .some((seg) => seg === '' || seg === '.' || seg === '..');
}

const SYNC_MODES: AgentSyncMode[] = ['auto', 'live', 'interval', 'start_end'];

function syncModeOf(v: string): AgentSyncMode {
  const found = SYNC_MODES.find((m) => m === v);
  return found ?? 'auto';
}

// The registry_auth field of a save: '' clears the stored credential, a complete
// user and token set a new one, anything else (undefined) keeps it.
function registryAuthField(cleared: boolean, user: string, token: string): string | undefined {
  if (cleared) return '';
  if (user.trim() === '' || token === '') return undefined;
  return JSON.stringify({ username: user.trim(), password: token });
}

// Create/edit form of one agent template: the template settings (spec 2) and the
// container definition it creates. A change of the container spec asks for
// confirmation first, because it ends the live sessions of the template.
export function AgentTemplateEditor({
  t,
  api,
  template,
  personal,
  onCreated,
  onDone,
  onCancel,
  onSwitched,
}: Readonly<{
  t: Translation;
  api: AgentTemplateEditorApi;
  // null on the create form.
  template: AgentTemplate | null;
  // A personal template: the servers come from the own-agents opt-in list.
  personal: boolean;
  onCreated: (created: AgentTemplate) => void;
  onDone: () => void;
  onCancel: () => void;
  // An image switch was recorded from the form: the saved template changed.
  onSwitched?: () => void;
}>) {
  const c = template?.container;
  const [savedId, setSavedId] = useState(template?.id ?? '');
  const [servers, setServers] = useState<AgentServerRef[] | null>(null);
  const [slug, setSlug] = useState(template?.slug ?? '');
  const [name, setName] = useState(template?.name ?? '');
  const [description, setDescription] = useState(template?.description ?? '');
  const [serverId, setServerId] = useState(c?.server_id ?? '');
  const [image, setImage] = useState(c?.image ?? '');
  const [autoUpdate, setAutoUpdate] = useState(c?.image_auto_update ?? false);
  // A new template's auto-update follows its image (on for a catalog image)
  // until the toggle is touched.
  const [autoTouched, setAutoTouched] = useState(false);
  // Any field was edited (change events bubble to the form's root): the image
  // actions on the saved definition wait until the form is saved.
  const [edited, setEdited] = useState(false);
  const choices = useWorkloadImageChoices(api);
  const [args, setArgs] = useState((c?.args ?? []).join('\n'));
  const [env, setEnv] = useState<EnvRow[]>(() => envRowsFromMap(c?.env));
  const [memory, setMemory] = useState(String(c?.memory_mb ?? DEFAULT_MEMORY_MB));
  const [cpu, setCpu] = useState(c?.cpu_millis == null ? '' : String(c.cpu_millis));
  const [isolation, setIsolation] = useState<WorkloadIsolation>(c?.isolation ?? 'container');
  const [startup, setStartup] = useState(
    String(c?.startup_timeout_seconds ?? DEFAULT_STARTUP_SECONDS),
  );
  const [registryUser, setRegistryUser] = useState('');
  const [registryToken, setRegistryToken] = useState('');
  const [registryCleared, setRegistryCleared] = useState(false);
  const [repoUrl, setRepoUrl] = useState(template?.repo_url ?? '');
  const [repoRef, setRepoRef] = useState(template?.repo_ref ?? '');
  const [repoEditable, setRepoEditable] = useState(template?.repo_user_editable ?? true);
  const [repoHosts, setRepoHosts] = useState((template?.repo_hosts ?? []).join('\n'));
  const [maxSessions, setMaxSessions] = useState(String(template?.max_sessions ?? 10));
  const [idle, setIdle] = useState(String(template?.idle_timeout_seconds ?? 1800));
  const [maxSeconds, setMaxSeconds] = useState(String(template?.max_session_seconds ?? 86400));
  const [approval, setApproval] = useState<AgentApproval>(template?.approval ?? 'agent');
  const [bindAddress, setBindAddress] = useState(template?.bind_run_token_address ?? true);
  const [catalogAllowHttp, setCatalogAllowHttp] = useState(template?.catalog_allow_http ?? false);
  const [approvalWait, setApprovalWait] = useState(String(template?.approval_wait_seconds ?? 3300));
  const [taskWait, setTaskWait] = useState(String(template?.task_permission_wait_seconds ?? 600));
  const [initialMode, setInitialMode] = useState(template?.initial_mode ?? 'agent');
  const [defaultModel, setDefaultModel] = useState(template?.default_model ?? '');
  const [syncMode, setSyncMode] = useState<AgentSyncMode>(template?.sync_mode ?? 'auto');
  const [syncInterval, setSyncInterval] = useState(String(template?.sync_interval_seconds ?? 30));
  const [workspaceUid, setWorkspaceUid] = useState(String(template?.workspace_uid ?? 1000));
  const [workspaceGid, setWorkspaceGid] = useState(String(template?.workspace_gid ?? 1000));
  const [stateDir, setStateDir] = useState(template?.state_dir ?? '');
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  // A new template starts on the latest agent-codex of the catalog, when it has one.
  const prefilled = useRef(false);
  useEffect(() => {
    if (template || prefilled.current || choices.length === 0) return;
    prefilled.current = true;
    const latest = latestChoiceVersion(choices.find((x) => x.name === DEFAULT_CATALOG_IMAGE));
    if (!latest || image !== '') return;
    setImage(latest.reference);
    setAutoUpdate(true);
    // Once, when the choices arrive; later edits of the field must not re-run it.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [choices, template]);

  function changeImage(next: string) {
    setImage(next);
    if (!savedId && !autoTouched) setAutoUpdate(next.startsWith(`${IMAGE_REGISTRY_HOST}/`));
  }

  useEffect(() => {
    let live = true;
    const load: Promise<AgentServerRef[]> = personal
      ? api.myAgentServers()
      : api.listWorkloadServers().then((r) =>
          r.data.filter(runsDefinitions).map((s: PortalServer) => ({
            id: s.id,
            name: s.name,
            isolation_policy: s.workload?.isolation_policy,
          })),
        );
    load.then(
      (list) => {
        if (live) setServers(list);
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
  }, [api, t, personal]);

  const serverOptions = serverOptionsWith(servers, c);
  // A vm-only server runs every template in a VM: the select is fixed to VM.
  const vmOnly = serverOptions.find((s) => s.id === serverId)?.isolation_policy === 'vm';
  const shownIsolation: WorkloadIsolation = vmOnly ? 'vm' : isolation;
  const noServers = servers !== null && serverOptions.length === 0;
  const registryStored = Boolean(c?.registry_auth_set) && !registryCleared;
  const registryPartial =
    !registryCleared && (registryUser.trim() === '') !== (registryToken === '');
  const envDups = duplicateEnvNames(env);
  const slugOk = savedId !== '' || agentSlugValid(slug.trim());
  const numbersOk = draftNumbersValid({
    maxSessions,
    idle,
    maxSeconds,
    approvalWait,
    taskWait,
    memory,
    startup,
    cpu,
    syncInterval,
    workspaceUid,
    workspaceGid,
  });
  const stateDirOk = stateDirValid(stateDir);
  const valid =
    !busy &&
    !noServers &&
    serverId !== '' &&
    image.trim() !== '' &&
    slugOk &&
    numbersOk &&
    stateDirOk &&
    !registryPartial &&
    envDups.length === 0;

  function body(): AgentTemplateRequest {
    const out: AgentTemplateRequest = {
      ...(savedId ? {} : { slug: slug.trim(), personal }),
      name: name.trim(),
      description: description.trim(),
      repo_url: repoUrl.trim(),
      repo_ref: repoRef.trim(),
      repo_user_editable: repoEditable,
      repo_hosts: lines(repoHosts),
      max_sessions: Number(maxSessions),
      idle_timeout_seconds: Number(idle),
      max_session_seconds: Number(maxSeconds),
      approval,
      bind_run_token_address: bindAddress,
      catalog_allow_http: catalogAllowHttp,
      approval_wait_seconds: Number(approvalWait),
      task_permission_wait_seconds: Number(taskWait),
      initial_mode: initialMode.trim(),
      default_model: defaultModel.trim(),
      sync_mode: syncMode,
      sync_interval_seconds: Number(syncInterval),
      workspace_uid: Number(workspaceUid),
      workspace_gid: Number(workspaceGid),
      state_dir: stateDir.trim(),
      server_id: serverId,
      image: image.trim(),
      args: args.split(/\r?\n/).filter((line) => line !== ''),
      env: envMapFromRows(env),
      memory_mb: Number(memory),
      cpu_millis: optionalNumber(cpu),
      startup_timeout_seconds: Number(startup),
      isolation,
    };
    if (!savedId || autoTouched) out.image_auto_update = autoUpdate;
    const registryAuth = registryAuthField(registryCleared, registryUser, registryToken);
    if (registryAuth !== undefined) out.registry_auth = registryAuth;
    return out;
  }

  async function save() {
    setBusy(true);
    setError('');
    try {
      if (savedId) {
        await api.updateAgentTemplate(savedId, body());
      } else {
        const created = await api.createAgentTemplate(body());
        setSavedId(created.id);
        // The parent turns the form into the edit form of the created template.
        onCreated(created);
        return;
      }
      onDone();
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  function onSave() {
    const b = body();
    if (
      template &&
      containerSpecChanged(template, {
        serverId,
        image: b.image,
        args: b.args,
        env: b.env,
        memoryMb: b.memory_mb,
        cpuMillis: b.cpu_millis,
        isolation: b.isolation,
      })
    ) {
      setConfirming(true);
      return;
    }
    void save();
  }

  return (
    <Box
      sx={{ display: 'grid', gap: 2 }}
      onChange={(e) => {
        // A portal child (the switch dialog) bubbles through the React tree too.
        if (e.currentTarget.contains(e.target as Node)) setEdited(true);
      }}
    >
      {template?.state === 'agent_unsupported' && (
        <Alert severity="warning" data-testid="agent-unsupported">
          {t.agentTemplateUnsupported}
        </Alert>
      )}
      {!savedId && (
        <Field
          id="agent-slug"
          label={t.agentTemplateSlugLabel}
          value={slug}
          onChange={(e) => setSlug(e.target.value)}
          helperText={slug !== '' && !slugOk ? t.agentTemplateSlugInvalid : t.agentTemplateSlugHelp}
          error={slug !== '' && !slugOk}
          required
        />
      )}
      <Field
        id="agent-name"
        label={t.agentTemplateNameLabel}
        value={name}
        onChange={(e) => setName(e.target.value)}
      />
      <Field
        id="agent-description"
        label={t.agentTemplateDescriptionLabel}
        value={description}
        onChange={(e) => setDescription(e.target.value)}
        multiline
        minRows={2}
      />

      <Box>
        <SelectField
          id="agent-server"
          label={t.workloadContainerServerLabel}
          value={serverId}
          onChange={(e) => setServerId(e.target.value)}
          disabled={noServers}
          fullWidth
          required
        >
          <option value="">{t.agentTemplateServerPlaceholder}</option>
          {serverOptions.map((s) => (
            <option key={s.id} value={s.id}>
              {s.name}
            </option>
          ))}
        </SelectField>
        {noServers && (
          <FormHelperText>
            {personal ? t.agentTemplateNoOwnServers : t.workloadContainerNoDockerServers}
          </FormHelperText>
        )}
      </Box>
      <Field
        id="agent-image"
        label={t.workloadContainerImageLabel}
        value={image}
        onChange={(e) => changeImage(e.target.value)}
        helperText={t.workloadContainerImageHelp}
        required
      />
      <WorkloadImageEditorSection
        t={t}
        api={api}
        idPrefix="agent"
        choices={choices}
        image={image}
        onImageChange={changeImage}
        autoUpdate={autoUpdate}
        onAutoUpdateChange={(on) => {
          setAutoTouched(true);
          setAutoUpdate(on);
        }}
        fields={c}
        definitionId={template?.container_id ?? ''}
        savedImage={c?.image ?? ''}
        definitionName={template?.name ?? name}
        dirty={
          edited ||
          image !== (c?.image ?? '') ||
          autoUpdate !== (c?.image_auto_update ?? false) ||
          // The Selects raise no bubbled change event: compare their values.
          serverId !== (c?.server_id ?? '') ||
          isolation !== (c?.isolation ?? 'container') ||
          approval !== (template?.approval ?? 'agent') ||
          initialMode !== (template?.initial_mode ?? 'agent') ||
          defaultModel !== (template?.default_model ?? '') ||
          syncMode !== (template?.sync_mode ?? 'auto')
        }
        onSwitched={() => onSwitched?.()}
      />
      <Field
        id="agent-args"
        label={t.workloadContainerArgsLabel}
        value={args}
        onChange={(e) => setArgs(e.target.value)}
        helperText={t.workloadContainerArgsHelp}
        multiline
        minRows={2}
      />
      <WorkloadEnvRows t={t} rows={env} onChange={setEnv} />
      <FormHelperText sx={{ mt: -1 }}>{t.agentTemplateEnvHelp}</FormHelperText>
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr 1fr' } }}>
        <Field
          id="agent-memory"
          type="number"
          label={t.workloadContainerMemoryLabel}
          value={memory}
          onChange={(e) => setMemory(e.target.value)}
          inputProps={{ min: 16, step: 1 }}
        />
        <Field
          id="agent-cpu"
          type="number"
          label={t.workloadContainerCpuLabel}
          value={cpu}
          onChange={(e) => setCpu(e.target.value)}
          helperText={t.workloadContainerCpuHelp}
          inputProps={{ min: 1, step: 1 }}
        />
        <Field
          id="agent-startup"
          type="number"
          label={t.workloadContainerStartupTimeoutLabel}
          value={startup}
          onChange={(e) => setStartup(e.target.value)}
          inputProps={{ min: 0, max: 3600, step: 1 }}
        />
      </Box>
      <Box>
        <SelectField
          id="agent-isolation"
          label={t.workloadContainerIsolationLabel}
          value={shownIsolation}
          onChange={(e) => setIsolation(e.target.value === 'vm' ? 'vm' : 'container')}
          disabled={vmOnly}
          helperText={
            vmOnly ? t.workloadContainerIsolationVmOnlyHint : t.workloadContainerIsolationHelp
          }
          fullWidth
        >
          <option value="container">{t.workloadContainerIsolationContainer}</option>
          <option value="vm">{t.workloadContainerIsolationVm}</option>
        </SelectField>
        {(shownIsolation === 'vm' || c?.effective_isolation === 'vm') && (
          <FormHelperText data-testid="agent-vcpus">
            {t.workloadContainerVcpus(vmVcpus(optionalNumber(cpu)))}
          </FormHelperText>
        )}
        {!vmOnly && c?.effective_isolation === 'vm' && isolation === 'container' && (
          <FormHelperText>{t.workloadContainerIsolationVmOnlyHint}</FormHelperText>
        )}
      </Box>
      <Box sx={{ display: 'grid', gap: 1 }}>
        <Box sx={{ fontWeight: 600 }}>
          {t.workloadContainerRegistryAuthLabel}
          {registryStored ? ` · ${t.workloadContainerRegistryAuthSet}` : ''}
        </Box>
        {registryCleared ? (
          <Box sx={{ color: 'text.secondary' }}>{t.workloadContainerRegistryAuthCleared}</Box>
        ) : (
          <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
            <Field
              id="agent-registry-user"
              label={t.workloadContainerRegistryUserLabel}
              value={registryUser}
              autoComplete="off"
              onChange={(e) => setRegistryUser(e.target.value)}
            />
            <Field
              id="agent-registry-token"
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
        {c?.registry_auth_set && (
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

      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <Field
          id="agent-repo-url"
          label={t.agentTemplateRepoUrlLabel}
          value={repoUrl}
          onChange={(e) => setRepoUrl(e.target.value)}
          helperText={t.agentTemplateRepoUrlHelp}
        />
        <Field
          id="agent-repo-ref"
          label={t.agentTemplateRepoRefLabel}
          value={repoRef}
          onChange={(e) => setRepoRef(e.target.value)}
        />
      </Box>
      <FormControlLabel
        control={
          <Checkbox checked={repoEditable} onChange={(e) => setRepoEditable(e.target.checked)} />
        }
        label={t.agentTemplateRepoEditableLabel}
      />
      <Field
        id="agent-repo-hosts"
        label={t.agentTemplateRepoHostsLabel}
        value={repoHosts}
        onChange={(e) => setRepoHosts(e.target.value)}
        helperText={t.agentTemplateRepoHostsHelp}
        multiline
        minRows={2}
      />

      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr 1fr' } }}>
        <Field
          id="agent-max-sessions"
          type="number"
          label={t.agentTemplateMaxSessionsLabel}
          value={maxSessions}
          onChange={(e) => setMaxSessions(e.target.value)}
          helperText={t.agentTemplateMaxSessionsHelp}
          inputProps={{ min: 1, max: 200, step: 1 }}
        />
        <Field
          id="agent-idle"
          type="number"
          label={t.agentTemplateIdleLabel}
          value={idle}
          onChange={(e) => setIdle(e.target.value)}
          helperText={t.agentTemplateIdleHelp}
          inputProps={{ min: 1, step: 1 }}
        />
        <Field
          id="agent-max-seconds"
          type="number"
          label={t.agentTemplateMaxSecondsLabel}
          value={maxSeconds}
          onChange={(e) => setMaxSeconds(e.target.value)}
          helperText={t.agentTemplateMaxSecondsHelp}
          inputProps={{ min: 60, step: 1 }}
        />
      </Box>
      <SelectField
        id="agent-approval"
        label={t.agentTemplateApprovalLabel}
        value={approval}
        onChange={(e) => setApproval(e.target.value === 'auto_reject' ? 'auto_reject' : 'agent')}
        helperText={
          approval === 'agent'
            ? t.agentTemplateApprovalAgentHelp
            : t.agentTemplateApprovalRejectHelp
        }
        fullWidth
      >
        <option value="agent">{t.agentTemplateApprovalAgent}</option>
        <option value="auto_reject">{t.agentTemplateApprovalAutoReject}</option>
      </SelectField>
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <Field
          id="agent-approval-wait"
          type="number"
          label={t.agentTemplateApprovalWaitLabel}
          value={approvalWait}
          onChange={(e) => setApprovalWait(e.target.value)}
          helperText={t.agentTemplateApprovalWaitHelp}
          inputProps={{ min: 60, max: 3500, step: 1 }}
        />
        <Field
          id="agent-task-wait"
          type="number"
          label={t.agentTemplateTaskWaitLabel}
          value={taskWait}
          onChange={(e) => setTaskWait(e.target.value)}
          helperText={t.agentTemplateTaskWaitHelp}
          inputProps={{ min: 1, step: 1 }}
        />
      </Box>
      <FormControlLabel
        control={
          <Checkbox checked={bindAddress} onChange={(e) => setBindAddress(e.target.checked)} />
        }
        label={t.agentTemplateBindAddressLabel}
      />
      <FormHelperText sx={{ mt: -1.5 }}>{t.agentTemplateBindAddressHelp}</FormHelperText>
      <FormControlLabel
        control={
          <Checkbox
            checked={catalogAllowHttp}
            onChange={(e) => setCatalogAllowHttp(e.target.checked)}
          />
        }
        label={t.agentTemplateCatalogAllowHttpLabel}
      />
      <FormHelperText sx={{ mt: -1.5 }}>{t.agentTemplateCatalogAllowHttpHelp}</FormHelperText>
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <Field
          id="agent-initial-mode"
          label={t.agentTemplateInitialModeLabel}
          value={initialMode}
          onChange={(e) => setInitialMode(e.target.value)}
          helperText={t.agentTemplateInitialModeHelp}
        />
        <Field
          id="agent-default-model"
          label={t.agentTemplateDefaultModelLabel}
          value={defaultModel}
          onChange={(e) => setDefaultModel(e.target.value)}
          helperText={t.agentTemplateDefaultModelHelp}
        />
      </Box>

      <Box sx={{ fontWeight: 600 }}>{t.agentTemplateSyncHeading}</Box>
      <FormHelperText sx={{ mt: -1.5 }}>{t.agentTemplateSyncHelp}</FormHelperText>
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <SelectField
          id="agent-sync-mode"
          label={t.agentTemplateSyncModeLabel}
          value={syncMode}
          onChange={(e) => setSyncMode(syncModeOf(e.target.value))}
          helperText={t.agentTemplateSyncModeHelp}
          fullWidth
        >
          <option value="auto">{t.agentTemplateSyncModeAuto}</option>
          <option value="live">{t.agentTemplateSyncModeLive}</option>
          <option value="interval">{t.agentTemplateSyncModeInterval}</option>
          <option value="start_end">{t.agentTemplateSyncModeStartEnd}</option>
        </SelectField>
        <Field
          id="agent-sync-interval"
          type="number"
          label={t.agentTemplateSyncIntervalLabel}
          value={syncInterval}
          onChange={(e) => setSyncInterval(e.target.value)}
          helperText={t.agentTemplateSyncIntervalHelp}
          inputProps={{ min: 5, max: 86400, step: 1 }}
        />
      </Box>
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr 1fr' } }}>
        <Field
          id="agent-workspace-uid"
          type="number"
          label={t.agentTemplateWorkspaceUidLabel}
          value={workspaceUid}
          onChange={(e) => setWorkspaceUid(e.target.value)}
          inputProps={{ min: 0, step: 1 }}
        />
        <Field
          id="agent-workspace-gid"
          type="number"
          label={t.agentTemplateWorkspaceGidLabel}
          value={workspaceGid}
          onChange={(e) => setWorkspaceGid(e.target.value)}
          inputProps={{ min: 0, step: 1 }}
        />
        <Field
          id="agent-state-dir"
          label={t.agentTemplateStateDirLabel}
          placeholder="/home/node/.codex"
          value={stateDir}
          onChange={(e) => setStateDir(e.target.value)}
          helperText={stateDirOk ? t.agentTemplateStateDirHelp : t.agentTemplateStateDirInvalid}
          error={!stateDirOk}
        />
      </Box>

      {error && <Alert severity="error">{error}</Alert>}
      <Box sx={{ display: 'flex', gap: 1 }}>
        <Button type="button" variant="contained" disabled={!valid} onClick={onSave}>
          {t.save}
        </Button>
        <Button type="button" variant="outlined" onClick={onCancel} disabled={busy}>
          {t.cancel}
        </Button>
      </Box>
      <ConfirmDialog
        open={confirming}
        title={t.agentTemplateSpecChangeTitle}
        body={t.agentTemplateSpecChangeBody}
        confirmLabel={t.save}
        cancelLabel={t.cancel}
        onConfirm={() => {
          setConfirming(false);
          void save();
        }}
        onCancel={() => setConfirming(false)}
      />
    </Box>
  );
}
