// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Alert, Box, Button, Checkbox, FormControlLabel, FormHelperText } from '@mui/material';
import type { AgentTemplate, VaultEntry, VaultEntryRequest, VaultKind } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { Field } from './shared/Field';
import { MultiSelectField } from './shared/MultiSelectField';
import { SelectField } from './shared/SelectField';
import { formatPortalError } from './shared/format';
import { useToast } from './shared/ToastProvider';

export type VaultEntryEditorApi = Pick<
  PortalApi,
  | 'createVaultEntry'
  | 'updateVaultEntry'
  | 'setVaultEntryAgents'
  | 'listAgentTemplates'
  | 'usableAgentTemplates'
>;

const NAME_RE = /^[a-z][a-z0-9_-]{0,63}$/;
const ENV_RE = /^[A-Z][A-Z0-9_]{0,63}$/;

export function vaultNameValid(name: string): boolean {
  return NAME_RE.test(name);
}

export function vaultReleaseEnvValid(env: string): boolean {
  return env === '' || ENV_RE.test(env);
}

// A secret entry is usable only through release, and an env name needs release.
export function vaultReleaseConsistent(kind: VaultKind, release: boolean, env: string): boolean {
  return release || (kind !== 'secret' && env === '');
}

// The helper text of the kind select: what an entry of that kind does.
export function vaultKindHelp(t: Translation, kind: VaultKind): string {
  if (kind === 'git') return t.vaultKindGitHelp;
  if (kind === 'http') return t.vaultKindHttpHelp;
  return t.vaultKindSecretHelp;
}

// The form state a save sends (VaultEntryEditor's fields).
interface VaultDraft {
  editing: boolean;
  name: string;
  kind: VaultKind;
  host: string;
  pathPrefix: string;
  username: string;
  allowPush: boolean;
  baseUrl: string;
  headerName: string;
  headerPrefix: string;
  allowPrivate: boolean;
  release: boolean;
  releaseEnv: string;
  // The new value, sent only when valueRequired (a create, or a replace).
  value: string;
  valueRequired: boolean;
}

// The request body of a save: the fields of the other kinds go out empty, the name
// only on create (it cannot change).
function vaultEntryBody(d: VaultDraft): VaultEntryRequest {
  const git = d.kind === 'git';
  const http = d.kind === 'http';
  const out: VaultEntryRequest = {
    ...(d.editing ? {} : { name: d.name }),
    kind: d.kind,
    host: git ? d.host.trim() : '',
    path_prefix: git ? d.pathPrefix.trim() : '',
    username: git ? d.username.trim() : '',
    allow_push: git && d.allowPush,
    base_url: http ? d.baseUrl.trim() : '',
    header_name: http ? d.headerName.trim() : '',
    allow_private_address: d.kind !== 'secret' && d.allowPrivate,
    release_allowed: d.release,
    release_env: d.release ? d.releaseEnv.trim() : '',
  };
  if (http) out.header_prefix = d.headerPrefix;
  if (d.valueRequired) out.value = d.value;
  return out;
}

// The create/edit form of one vault entry. The stored value is write-only: the
// form never shows it, only that one is set, with a button to replace it. The
// agent grants of a saved entry are edited below the form.
export function VaultEntryEditor({
  t,
  api,
  entry,
  shared,
  systemAdminMode,
  onCreated,
  onDone,
  onCancel,
}: Readonly<{
  t: Translation;
  api: VaultEntryEditorApi;
  // null on the create form.
  entry: VaultEntry | null;
  // The shared (system) vault: the entries have no owner.
  shared: boolean;
  // Only a system admin may target a private address.
  systemAdminMode: boolean;
  onCreated: (created: VaultEntry) => void;
  onDone: () => void;
  onCancel: () => void;
}>) {
  const { showSuccess, showError } = useToast();
  const editing = entry !== null;
  const [name, setName] = useState(entry?.name ?? '');
  const [kind, setKind] = useState<VaultKind>(entry?.kind ?? 'git');
  const [value, setValue] = useState('');
  const [replacing, setReplacing] = useState(false);
  const [host, setHost] = useState(entry?.host ?? '');
  const [pathPrefix, setPathPrefix] = useState(entry?.path_prefix ?? '');
  const [username, setUsername] = useState(entry?.username ?? '');
  const [allowPush, setAllowPush] = useState(entry?.allow_push ?? false);
  const [baseUrl, setBaseUrl] = useState(entry?.base_url ?? '');
  const [headerName, setHeaderName] = useState(entry?.header_name ?? '');
  const [headerPrefix, setHeaderPrefix] = useState(entry?.header_prefix ?? 'Bearer ');
  const [allowPrivate, setAllowPrivate] = useState(entry?.allow_private_address ?? false);
  const [release, setRelease] = useState(entry?.release_allowed ?? false);
  const [releaseEnv, setReleaseEnv] = useState(entry?.release_env ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const valueRequired = !editing || replacing;
  const valueOk = !valueRequired || value !== '';
  const releaseOk = vaultReleaseConsistent(kind, release, releaseEnv);
  const valid =
    !busy &&
    (editing || vaultNameValid(name)) &&
    valueOk &&
    releaseOk &&
    vaultReleaseEnvValid(releaseEnv) &&
    (kind !== 'git' || host.trim() !== '') &&
    (kind !== 'http' || baseUrl.trim() !== '');

  function body(): VaultEntryRequest {
    return vaultEntryBody({
      editing,
      name,
      kind,
      host,
      pathPrefix,
      username,
      allowPush,
      baseUrl,
      headerName,
      headerPrefix,
      allowPrivate,
      release,
      releaseEnv,
      value,
      valueRequired,
    });
  }

  async function save() {
    setBusy(true);
    setError('');
    try {
      if (entry) {
        await api.updateVaultEntry(shared, entry.id, body());
        setValue('');
        onDone();
      } else {
        const created = await api.createVaultEntry(shared, body());
        setValue('');
        onCreated(created);
      }
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      // The typed value stays after a failed save so it can be retried; it is
      // cleared from state once a save succeeded.
      setBusy(false);
    }
  }

  return (
    <Box sx={{ display: 'grid', gap: 2 }}>
      <Field
        id="vault-name"
        label={t.vaultNameLabel}
        value={name}
        onChange={(e) => setName(e.target.value)}
        helperText={
          name !== '' && !editing && !vaultNameValid(name) ? t.vaultNameInvalid : t.vaultNameHelp
        }
        error={name !== '' && !editing && !vaultNameValid(name)}
        disabled={editing}
        required
      />
      <SelectField
        id="vault-kind"
        label={t.vaultKindLabel}
        value={kind}
        onChange={(e) => setKind(e.target.value as VaultKind)}
        helperText={vaultKindHelp(t, kind)}
        disabled={editing}
        fullWidth
      >
        <option value="git">{t.vaultKindGit}</option>
        <option value="http">{t.vaultKindHttp}</option>
        <option value="secret">{t.vaultKindSecret}</option>
      </SelectField>

      {/* The value is write-only: a stored one shows as "set" and can be replaced. */}
      <Box data-testid="vault-value">
        {editing && !replacing ? (
          <Box sx={{ display: 'flex', alignItems: 'center', gap: 1.5 }}>
            <Box sx={{ fontWeight: 600 }}>
              {t.vaultValueLabel}: {entry.value_set ? t.vaultValueSet : t.vaultValueNotSet}
            </Box>
            <Button type="button" size="small" onClick={() => setReplacing(true)}>
              {t.vaultValueReplace}
            </Button>
          </Box>
        ) : (
          <Box sx={{ display: 'flex', gap: 1, alignItems: 'flex-start' }}>
            <Field
              id="vault-value-input"
              type="password"
              label={editing ? t.vaultValueNewLabel : t.vaultValueLabel}
              value={value}
              autoComplete="new-password"
              onChange={(e) => setValue(e.target.value)}
              helperText={t.vaultValueHelp}
              required
              sx={{ flex: 1 }}
            />
            {editing && (
              <Button
                type="button"
                size="small"
                onClick={() => {
                  setReplacing(false);
                  setValue('');
                }}
              >
                {t.vaultValueKeep}
              </Button>
            )}
          </Box>
        )}
      </Box>

      {kind === 'git' && (
        <>
          <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr 1fr' } }}>
            <Field
              id="vault-host"
              label={t.vaultHostLabel}
              value={host}
              onChange={(e) => setHost(e.target.value)}
              helperText={t.vaultHostHelp}
              required
            />
            <Field
              id="vault-path-prefix"
              label={t.vaultPathPrefixLabel}
              value={pathPrefix}
              onChange={(e) => setPathPrefix(e.target.value)}
              helperText={t.vaultPathPrefixHelp}
            />
            <Field
              id="vault-username"
              label={t.vaultUsernameLabel}
              value={username}
              onChange={(e) => setUsername(e.target.value)}
              helperText={t.vaultUsernameHelp}
            />
          </Box>
          <FormControlLabel
            control={
              <Checkbox checked={allowPush} onChange={(e) => setAllowPush(e.target.checked)} />
            }
            label={t.vaultAllowPushLabel}
          />
        </>
      )}
      {kind === 'http' && (
        <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '2fr 1fr 1fr' } }}>
          <Field
            id="vault-base-url"
            label={t.vaultBaseUrlLabel}
            value={baseUrl}
            onChange={(e) => setBaseUrl(e.target.value)}
            helperText={t.vaultBaseUrlHelp}
            required
          />
          <Field
            id="vault-header-name"
            label={t.vaultHeaderNameLabel}
            value={headerName}
            onChange={(e) => setHeaderName(e.target.value)}
            helperText={t.vaultHeaderNameHelp}
          />
          <Field
            id="vault-header-prefix"
            label={t.vaultHeaderPrefixLabel}
            value={headerPrefix}
            onChange={(e) => setHeaderPrefix(e.target.value)}
            helperText={t.vaultHeaderPrefixHelp}
          />
        </Box>
      )}
      {kind !== 'secret' && systemAdminMode && (
        <Box>
          <FormControlLabel
            control={
              <Checkbox
                checked={allowPrivate}
                onChange={(e) => setAllowPrivate(e.target.checked)}
              />
            }
            label={t.vaultAllowPrivateLabel}
          />
          <FormHelperText sx={{ mt: -0.5 }}>{t.vaultAllowPrivateHelp}</FormHelperText>
        </Box>
      )}

      <Box>
        <FormControlLabel
          control={<Checkbox checked={release} onChange={(e) => setRelease(e.target.checked)} />}
          label={t.vaultReleaseLabel}
        />
        {release && (
          <Alert severity="warning" data-testid="vault-release-warning" sx={{ mt: 0.5 }}>
            {t.vaultReleaseWarning}
          </Alert>
        )}
        {!releaseOk && (
          <FormHelperText error data-testid="vault-release-required">
            {kind === 'secret' ? t.vaultSecretNeedsRelease : t.vaultEnvNeedsRelease}
          </FormHelperText>
        )}
      </Box>
      {release && (
        <Field
          id="vault-release-env"
          label={t.vaultReleaseEnvLabel}
          value={releaseEnv}
          onChange={(e) => setReleaseEnv(e.target.value)}
          helperText={
            vaultReleaseEnvValid(releaseEnv) ? t.vaultReleaseEnvHelp : t.vaultReleaseEnvInvalid
          }
          error={!vaultReleaseEnvValid(releaseEnv)}
        />
      )}

      {error && <Alert severity="error">{error}</Alert>}
      <Box sx={{ display: 'flex', gap: 1 }}>
        <Button type="button" variant="contained" disabled={!valid} onClick={() => void save()}>
          {t.save}
        </Button>
        <Button type="button" variant="outlined" onClick={onCancel} disabled={busy}>
          {t.cancel}
        </Button>
      </Box>

      {entry && (
        <VaultEntryGrants
          key={entry.id}
          t={t}
          api={api}
          entry={entry}
          shared={shared}
          onError={(msg) => showError(msg)}
          onSaved={() => showSuccess(t.vaultGrantsSaved)}
        />
      )}
    </Box>
  );
}

// The agent templates whose sessions may use a saved entry (a full replace, saved on its own).
function VaultEntryGrants({
  t,
  api,
  entry,
  shared,
  onError,
  onSaved,
}: Readonly<{
  t: Translation;
  api: VaultEntryEditorApi;
  entry: VaultEntry;
  shared: boolean;
  onError: (msg: string) => void;
  onSaved: () => void;
}>) {
  const [templates, setTemplates] = useState<Pick<AgentTemplate, 'id' | 'name' | 'slug'>[]>([]);
  const [selected, setSelected] = useState<string[]>(entry.agent_template_ids);
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    let live = true;
    (shared ? api.listAgentTemplates() : api.usableAgentTemplates()).then(
      (list) => {
        if (live) setTemplates(list);
      },
      (err: unknown) => {
        if (live) onError(formatPortalError(err, t));
      },
    );
    return () => {
      live = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [api, shared]);

  // A grant to a template the viewer cannot list stays in the selection.
  const known = new Set(templates.map((x) => x.id));
  const options = [
    ...templates.map((x) => ({ value: x.id, label: x.name || x.slug, sublabel: x.slug })),
    ...selected.filter((id) => !known.has(id)).map((id) => ({ value: id, label: id })),
  ];

  async function save() {
    setBusy(true);
    try {
      const updated = await api.setVaultEntryAgents(shared, entry.id, selected);
      setSelected(updated.agent_template_ids);
      onSaved();
    } catch (err) {
      onError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Box sx={{ display: 'grid', gap: 1.5, borderTop: '1px solid var(--line)', pt: 2 }}>
      <Box sx={{ fontWeight: 600 }}>{t.vaultGrantsTitle}</Box>
      <FormHelperText sx={{ mt: -1 }}>{t.vaultGrantsHelp}</FormHelperText>
      <MultiSelectField
        id="vault-agents"
        label={t.vaultGrantsLabel}
        options={options}
        selected={selected}
        onChange={setSelected}
      />
      <Box>
        <Button type="button" variant="outlined" disabled={busy} onClick={() => void save()}>
          {t.vaultGrantsSave}
        </Button>
      </Box>
    </Box>
  );
}
