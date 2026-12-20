// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, Button, Checkbox, FormControlLabel, Typography } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import DeleteIcon from '@mui/icons-material/Delete';
import type { McpCredentialField, WorkloadContainer } from '../api';
import type { Translation } from './shared/types';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';

// One credential-field row of the form. rowKey is a client-side React key, never
// sent: the rows have no id of their own, and an index key would move a typed
// value to the wrong row when a row above it is removed.
export type McpCredentialRow = McpCredentialField & { rowKey: number };

let rowKeySeq = 0;
const nextRowKey = () => ++rowKeySeq;

// The container-specific part of the MCP server settings (mcpconf.ContainerSettings).
export type McpContainerDraft = {
  containerId: string;
  transport: 'http' | 'stdio';
  mcpPath: string;
  identity: 'none' | 'jwt' | 'per_user';
  maxInstances: string;
  credentials: McpCredentialRow[];
  // The stored limit as loaded, sent back while the identity is not per_user so
  // that switching away and back does not silently discard it. (Credential
  // fields cannot be stored without per_user, and the draft keeps its own rows.)
  storedMaxInstances?: number;
};

export const DEFAULT_MCP_PATH = '/mcp';
export const DEFAULT_MAX_INSTANCES = 20;
export const MAX_CREDENTIAL_FIELDS = 10;
const NAME_RE = /^[a-z][a-z0-9_]{0,31}$/;
const ENV_RE = /^[A-Z][A-Z0-9_]{0,63}$/;
const MAX_MCP_PATH = 256;
const MAX_CREDENTIAL_LABEL = 120;

// Mirrors mcpconf: a leading slash, no query, fragment, whitespace or `..`, at most 256.
export function mcpPathValid(path: string): boolean {
  const p = path.trim();
  return p.startsWith('/') && p.length <= MAX_MCP_PATH && !/[?#\s]/.test(p) && !p.includes('..');
}

export function initialContainerDraft(
  server: { container_id?: string; settings: Record<string, unknown> } | null,
): McpContainerDraft {
  const s = server?.settings ?? {};
  const transport = s.transport === 'stdio' ? 'stdio' : 'http';
  const identity = s.identity === 'jwt' || s.identity === 'per_user' ? s.identity : 'none';
  return {
    containerId: server?.container_id ?? '',
    transport,
    mcpPath: typeof s.mcp_path === 'string' ? s.mcp_path : DEFAULT_MCP_PATH,
    identity,
    maxInstances: String(
      typeof s.max_instances === 'number' ? s.max_instances : DEFAULT_MAX_INSTANCES,
    ),
    storedMaxInstances: typeof s.max_instances === 'number' ? s.max_instances : undefined,
    credentials: Array.isArray(s.user_credentials)
      ? (s.user_credentials as McpCredentialField[]).map((f) => ({
          rowKey: nextRowKey(),
          name: f.name,
          label: f.label,
          env: f.env,
          required: f.required === true,
        }))
      : [],
  };
}

// Client-side mirror of the backend rules, so an obviously wrong form cannot be
// saved; the backend stays the authority and its errors are shown as they come.
export function containerDraftValid(d: McpContainerDraft, creating: boolean): boolean {
  if (creating && d.containerId === '') return false;
  if (d.transport === 'http' && !mcpPathValid(d.mcpPath)) return false;
  if (d.identity === 'jwt' && d.transport === 'stdio') return false;
  if (d.identity === 'per_user' && !maxInstancesValid(d.maxInstances)) return false;
  return credentialsValid(d.credentials);
}

// A whole number of instances in [1, 200] written as plain digits.
function maxInstancesValid(text: string): boolean {
  const n = Number(text);
  return /^\d+$/.test(text.trim()) && n >= 1 && n <= 200;
}

// At most MAX_CREDENTIAL_FIELDS fields, each well-formed, with unique names and env vars.
function credentialsValid(credentials: readonly McpCredentialField[]): boolean {
  if (credentials.length > MAX_CREDENTIAL_FIELDS) return false;
  const names = new Set<string>();
  const envs = new Set<string>();
  for (const f of credentials) {
    if (!credentialFieldValid(f)) return false;
    if (names.has(f.name) || envs.has(f.env)) return false;
    names.add(f.name);
    envs.add(f.env);
  }
  return true;
}

function credentialFieldValid(f: McpCredentialField): boolean {
  return (
    f.label.trim().length <= MAX_CREDENTIAL_LABEL &&
    NAME_RE.test(f.name) &&
    ENV_RE.test(f.env) &&
    !f.env.startsWith('OP_')
  );
}

// The settings keys this form owns; the editor merges them over the stored ones.
export function containerDraftSettings(d: McpContainerDraft): Record<string, unknown> {
  const perUser = d.identity === 'per_user';
  return {
    transport: d.transport,
    mcp_path: d.transport === 'http' ? d.mcpPath.trim() : DEFAULT_MCP_PATH,
    identity: d.identity,
    // Not per_user: send back what was loaded (the backend ignores the limit and
    // refuses credential fields, so only an empty list is valid there).
    user_credentials: perUser ? d.credentials.map(({ rowKey: _rowKey, ...field }) => field) : [],
    max_instances: perUser
      ? Number(d.maxInstances)
      : (d.storedMaxInstances ?? DEFAULT_MAX_INSTANCES),
  };
}

function containerOptionLabel(c: WorkloadContainer): string {
  return c.name === c.slug ? c.name : `${c.name} (${c.slug})`;
}

// The container-kind form: the container, transport, path, identity, the
// credential fields of a per_user server and the instance limit.
export function McpContainerFields({
  t,
  draft,
  onChange,
  containers,
  creating,
}: Readonly<{
  t: Translation;
  draft: McpContainerDraft;
  onChange: (next: McpContainerDraft) => void;
  // Every container definition the caller can see; the picker keeps the mcp ones.
  containers: WorkloadContainer[];
  // Create form: the picker is editable; afterwards it is read-only.
  creating: boolean;
}>) {
  const mcpContainers = containers.filter((c) => c.workload_type === 'mcp');
  const current = containers.find((c) => c.id === draft.containerId);
  const set = (patch: Partial<McpContainerDraft>) => onChange({ ...draft, ...patch });
  const setField = (i: number, patch: Partial<McpCredentialField>) =>
    set({ credentials: draft.credentials.map((f, j) => (j === i ? { ...f, ...patch } : f)) });

  return (
    <>
      {creating ? (
        <SelectField
          id="mcp-container"
          label={t.mcpContainerLabel}
          value={draft.containerId}
          onChange={(e) => set({ containerId: e.target.value })}
          helperText={mcpContainers.length === 0 ? t.mcpContainerNoneAvailable : t.mcpContainerHelp}
          fullWidth
          required
        >
          <option value="">{t.mcpContainerPlaceholder}</option>
          {mcpContainers.map((c) => (
            <option key={c.id} value={c.id}>
              {containerOptionLabel(c)}
            </option>
          ))}
        </SelectField>
      ) : (
        <Field
          id="mcp-container"
          label={t.mcpContainerLabel}
          value={current ? containerOptionLabel(current) : draft.containerId}
          onChange={() => undefined}
          helperText={t.mcpContainerFixedHelp}
          disabled
        />
      )}
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <SelectField
          id="mcp-transport"
          label={t.mcpTransportLabel}
          value={draft.transport}
          onChange={(e) => {
            const transport = e.target.value === 'stdio' ? 'stdio' : 'http';
            // JWT identity needs HTTP: leaving it selected would only fail on save.
            set({
              transport,
              identity: transport === 'stdio' && draft.identity === 'jwt' ? 'none' : draft.identity,
            });
          }}
          helperText={t.mcpTransportHelp}
        >
          <option value="http">{t.mcpTransportHttp}</option>
          <option value="stdio">{t.mcpTransportStdio}</option>
        </SelectField>
        {draft.transport === 'http' && (
          <Field
            id="mcp-path"
            label={t.mcpPathLabel}
            value={draft.mcpPath}
            onChange={(e) => set({ mcpPath: e.target.value })}
            helperText={mcpPathValid(draft.mcpPath) ? t.mcpPathHelp : t.mcpPathInvalid}
            error={!mcpPathValid(draft.mcpPath)}
          />
        )}
      </Box>
      <SelectField
        id="mcp-identity"
        label={t.mcpIdentityLabel}
        value={draft.identity}
        onChange={(e) => set({ identity: e.target.value as McpContainerDraft['identity'] })}
        helperText={t.mcpIdentityHelp}
        fullWidth
      >
        <option value="none">{t.mcpIdentityNone}</option>
        {draft.transport === 'http' && <option value="jwt">{t.mcpIdentityJwt}</option>}
        <option value="per_user">{t.mcpIdentityPerUser}</option>
      </SelectField>
      {draft.identity === 'per_user' && (
        <>
          <Field
            id="mcp-max-instances"
            type="number"
            label={t.mcpMaxInstancesLabel}
            value={draft.maxInstances}
            onChange={(e) => set({ maxInstances: e.target.value })}
            helperText={t.mcpMaxInstancesHelp}
            inputProps={{ min: 1, max: 200, step: 1 }}
          />
          <Typography variant="subtitle2">{t.mcpCredentialsHeading}</Typography>
          <Typography variant="caption" color="text.secondary">
            {t.mcpCredentialsHelp}
          </Typography>
          {draft.credentials.map((f, i) => (
            <Box
              key={f.rowKey}
              data-testid={`mcp-credential-${i}`}
              sx={{ display: 'grid', gap: 1, gridTemplateColumns: { sm: '1fr 1fr 1fr auto auto' } }}
            >
              <Field
                id={`mcp-credential-name-${i}`}
                label={t.mcpCredentialName}
                value={f.name}
                onChange={(e) => setField(i, { name: e.target.value })}
              />
              <Field
                id={`mcp-credential-label-${i}`}
                label={t.mcpCredentialLabel}
                value={f.label}
                onChange={(e) => setField(i, { label: e.target.value })}
                error={f.label.trim().length > MAX_CREDENTIAL_LABEL}
                helperText={
                  f.label.trim().length > MAX_CREDENTIAL_LABEL
                    ? t.mcpCredentialLabelTooLong
                    : undefined
                }
              />
              <Field
                id={`mcp-credential-env-${i}`}
                label={t.mcpCredentialEnv}
                value={f.env}
                onChange={(e) => setField(i, { env: e.target.value })}
              />
              <FormControlLabel
                control={
                  <Checkbox
                    checked={f.required}
                    onChange={(e) => setField(i, { required: e.target.checked })}
                  />
                }
                label={t.mcpCredentialRequired}
              />
              <Button
                type="button"
                size="small"
                color="error"
                startIcon={<DeleteIcon fontSize="small" />}
                onClick={() => set({ credentials: draft.credentials.filter((_, j) => j !== i) })}
              >
                {t.mcpCredentialRemove}
              </Button>
            </Box>
          ))}
          <Box>
            <Button
              type="button"
              size="small"
              variant="outlined"
              startIcon={<AddIcon />}
              disabled={draft.credentials.length >= MAX_CREDENTIAL_FIELDS}
              onClick={() =>
                set({
                  credentials: [
                    ...draft.credentials,
                    { rowKey: nextRowKey(), name: '', label: '', env: '', required: true },
                  ],
                })
              }
            >
              {t.mcpCredentialAdd}
            </Button>
          </Box>
        </>
      )}
    </>
  );
}
