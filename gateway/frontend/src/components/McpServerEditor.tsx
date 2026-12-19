// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Alert, Box, Button, Checkbox, FormControlLabel, Typography } from '@mui/material';
import type {
  McpServer,
  McpServerKind,
  McpServerRequest,
  McpTestResult,
  WorkloadContainer,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { Field } from './shared/Field';
import { SelectField } from './shared/SelectField';
import { formatDate, formatPortalError } from './shared/format';
import { McpSecretField, secretValue, untouched, type SecretState } from './McpSecretField';
import { mcpKindLabel, mcpTestErrorLabel } from './shared/mcpLabels';
import {
  McpContainerFields,
  containerDraftSettings,
  containerDraftValid,
  initialContainerDraft,
} from './McpContainerFields';

export type McpServerEditorApi = Pick<
  PortalApi,
  'createMcpServer' | 'updateMcpServer' | 'testMcpServer' | 'listWorkloadContainers'
>;

type Settings = Record<string, unknown>;

const DEFAULT_MAX_RESULTS = 8;
const DEFAULT_FETCH_KIB = 5 * 1024;
const MIN_FETCH_KIB = 64;
const MAX_FETCH_KIB = 20 * 1024;
const DEFAULT_CALLS_PER_MINUTE = 30;
const MAX_DOMAINS = 200;
const ALL_KINDS: readonly McpServerKind[] = ['builtin_web_search', 'builtin_images', 'container'];
// A holder of the workload right (not an admin) creates container servers only.
const CONTAINER_ONLY: readonly McpServerKind[] = ['container'];

const str = (s: Settings, key: string, def = ''): string =>
  typeof s[key] === 'string' ? (s[key] as string) : def;
const strList = (s: Settings, key: string): string[] =>
  Array.isArray(s[key])
    ? (s[key] as unknown[]).filter((v): v is string => typeof v === 'string')
    : [];
const numText = (s: Settings, key: string, def: number): string =>
  typeof s[key] === 'number' ? String(s[key]) : String(def);

function lines(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter((l) => l !== '');
}

// A whole number in [lo, hi] written as plain digits.
function wholeInRange(text: string, lo: number, hi: number): boolean {
  if (!/^\d+$/.test(text.trim())) return false;
  const n = Number(text);
  return n >= lo && n <= hi;
}

// Create/edit form of one MCP server instance: the common fields and the
// settings form of its kind. The slug is chosen on create and immutable after.
// A created server is reported via onCreated (the page then shows its edit form,
// which carries the resource-group links); an update ends with onDone.
export function McpServerEditor({
  t,
  api,
  server,
  onCreated,
  onDone,
  onCancel,
  isAdmin = true,
}: Readonly<{
  t: Translation;
  api: McpServerEditorApi;
  // Built-in kinds are admin-only; others create container servers only.
  isAdmin?: boolean;
  // null on the create form.
  server: McpServer | null;
  onCreated: (created: McpServer) => void;
  onDone: () => void;
  onCancel: () => void;
}>) {
  const stored: Settings = server?.settings ?? {};
  const [kind, setKind] = useState<McpServerKind>(
    server?.kind ?? (isAdmin ? 'builtin_web_search' : 'container'),
  );
  const [slug, setSlug] = useState(server?.slug ?? '');
  const [name, setName] = useState(server?.name ?? '');
  const [description, setDescription] = useState(server?.description ?? '');
  const [enabled, setEnabled] = useState(server?.enabled ?? true);
  // Container servers default to approval (the built-ins to auto).
  const [approval, setApproval] = useState(
    str(stored, 'approval', server?.kind === 'container' ? 'required' : 'auto'),
  );
  // Container kind.
  const [container, setContainer] = useState(() => initialContainerDraft(server));
  const [containers, setContainers] = useState<WorkloadContainer[]>([]);
  const [callsPerMinute, setCallsPerMinute] = useState(
    numText(stored, 'calls_per_minute', DEFAULT_CALLS_PER_MINUTE),
  );
  // Web search.
  const [provider, setProvider] = useState(str(stored, 'provider', 'searxng'));
  const [searxngUrl, setSearxngUrl] = useState(str(stored, 'searxng_url'));
  const [searxngAuth, setSearxngAuth] = useState<SecretState>(untouched);
  const [braveKey, setBraveKey] = useState<SecretState>(untouched);
  const [filterMode, setFilterMode] = useState(str(stored, 'filter_mode', 'allowlist'));
  const [domains, setDomains] = useState(strList(stored, 'domains').join('\n'));
  const [maxResults, setMaxResults] = useState(numText(stored, 'max_results', DEFAULT_MAX_RESULTS));
  const initialFetchBytes = typeof stored.fetch_max_bytes === 'number' ? stored.fetch_max_bytes : 0;
  const initialFetchKib = initialFetchBytes ? String(Math.round(initialFetchBytes / 1024)) : '';
  const [fetchKib, setFetchKib] = useState(initialFetchKib || String(DEFAULT_FETCH_KIB));
  // Images.
  const [models, setModels] = useState(strList(stored, 'models').join('\n'));
  const [defaultModel, setDefaultModel] = useState(str(stored, 'default_model'));

  const [busy, setBusy] = useState(false);
  const [testing, setTesting] = useState(false);
  const [error, setError] = useState('');
  const [testResult, setTestResult] = useState<McpTestResult | null>(null);

  const isWebSearch = kind === 'builtin_web_search';
  const isContainer = kind === 'container';
  const creating = server === null;

  // The picker needs the container definitions; an existing server shows its own.
  useEffect(() => {
    if (!isContainer) return;
    let cancelled = false;
    api
      .listWorkloadContainers()
      .then((list) => {
        if (!cancelled) setContainers(list);
      })
      .catch((err: unknown) => {
        if (!cancelled) setError(formatPortalError(err, t));
      });
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isContainer, api]);
  const domainList = lines(domains);

  const numbersValid =
    wholeInRange(callsPerMinute, 1, 600) &&
    (!isWebSearch ||
      (wholeInRange(maxResults, 1, 20) &&
        wholeInRange(fetchKib, MIN_FETCH_KIB, MAX_FETCH_KIB) &&
        domainList.length <= MAX_DOMAINS));
  const settingsReady =
    numbersValid &&
    (!isWebSearch || provider !== 'searxng' || searxngUrl.trim() !== '') &&
    (!isContainer || containerDraftValid(container, creating));
  const nameOk = server !== null || slug.trim() !== '';

  function buildSettings(): Settings {
    // Keep keys this form does not know (a newer server may add some), but never
    // echo the masked *_set flags back.
    const out: Settings = {};
    for (const [k, v] of Object.entries(stored)) {
      if (!k.endsWith('_set')) out[k] = v;
    }
    out.calls_per_minute = Number(callsPerMinute);
    out.approval = approval;
    if (isWebSearch) {
      out.provider = provider;
      // Only the selected provider's settings are sent, so a hidden field cannot
      // block the save. The other provider's URL is sent empty, but its secret is
      // left out of the body, and an absent secret key keeps the stored value: a
      // stored Brave key or SearXNG header survives a provider switch, so switching
      // back needs no re-entry.
      out.searxng_url = provider === 'searxng' ? searxngUrl.trim() : '';
      out.filter_mode = filterMode;
      out.domains = domainList;
      out.max_results = Number(maxResults);
      out.fetch_max_bytes =
        fetchKib === initialFetchKib && initialFetchBytes
          ? initialFetchBytes
          : Number(fetchKib) * 1024;
      const auth = provider === 'searxng' ? secretValue(searxngAuth) : undefined;
      if (auth !== undefined) out.searxng_auth_header = auth;
      const key = provider === 'brave' ? secretValue(braveKey) : undefined;
      if (key !== undefined) out.brave_api_key = key;
    } else if (isContainer) {
      Object.assign(out, containerDraftSettings(container));
    } else {
      out.models = lines(models);
      out.default_model = defaultModel.trim();
    }
    return out;
  }

  async function save() {
    setBusy(true);
    setError('');
    try {
      const common = {
        name: name.trim(),
        description: description.trim(),
        enabled,
        settings: buildSettings(),
      };
      if (server) {
        const body: McpServerRequest = common;
        await api.updateMcpServer(server.id, body);
        onDone();
      } else {
        const created = await api.createMcpServer({
          ...common,
          slug: slug.trim(),
          kind,
          ...(isContainer ? { container_id: container.containerId } : {}),
        });
        onCreated(created);
      }
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setBusy(false);
    }
  }

  async function runTest() {
    if (!server) return;
    setTesting(true);
    setTestResult(null);
    setError('');
    try {
      setTestResult(await api.testMcpServer(server.id, buildSettings()));
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setTesting(false);
    }
  }

  const blockedAt = server?.provider_blocked_at;

  return (
    <Box sx={{ display: 'grid', gap: 2 }}>
      {server ? (
        <Typography variant="body2" color="text.secondary">
          {mcpKindLabel(t, server.kind)} · <code>{server.slug}</code>
        </Typography>
      ) : (
        <>
          <SelectField
            id="mcp-server-kind"
            label={t.mcpServerKindLabel}
            value={kind}
            onChange={(e) => {
              const next = e.target.value as McpServerKind;
              setKind(next);
              // The approval default follows the kind (container: required).
              setApproval(next === 'container' ? 'required' : 'auto');
            }}
            fullWidth
          >
            {(isAdmin ? ALL_KINDS : CONTAINER_ONLY).map((k) => (
              <option key={k} value={k}>
                {mcpKindLabel(t, k)}
              </option>
            ))}
          </SelectField>
          <Field
            id="mcp-server-slug"
            label={t.mcpServerSlugLabel}
            value={slug}
            onChange={(e) => setSlug(e.target.value)}
            helperText={t.mcpServerSlugHelp}
            required
          />
        </>
      )}
      <Field
        id="mcp-server-name"
        label={t.mcpServerNameLabel}
        value={name}
        onChange={(e) => setName(e.target.value)}
      />
      <Field
        id="mcp-server-description"
        label={t.mcpServerDescriptionLabel}
        value={description}
        onChange={(e) => setDescription(e.target.value)}
        multiline
        minRows={2}
      />
      <FormControlLabel
        control={<Checkbox checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />}
        label={t.mcpServerEnabledLabel}
      />

      <Typography variant="subtitle2">{t.mcpSettingsHeading}</Typography>
      {isWebSearch ? (
        <>
          <SelectField
            id="mcp-provider"
            label={t.mcpProviderLabel}
            value={provider}
            onChange={(e) => setProvider(e.target.value)}
            fullWidth
          >
            <option value="searxng">{t.mcpProviderSearxng}</option>
            <option value="brave">{t.mcpProviderBrave}</option>
            <option value="duckduckgo">{t.mcpProviderDuckDuckGo}</option>
          </SelectField>
          {provider === 'duckduckgo' && (
            <Alert severity="warning" data-testid="mcp-duckduckgo-warning">
              {t.mcpDuckDuckGoWarning}
              {blockedAt && (
                <Box component="span" sx={{ display: 'block', mt: 0.5 }}>
                  {t.mcpProviderBlockedAt(formatDate(blockedAt, blockedAt))}
                </Box>
              )}
            </Alert>
          )}
          {provider === 'searxng' && (
            <>
              <Field
                id="mcp-searxng-url"
                label={t.mcpSearxngUrlLabel}
                value={searxngUrl}
                onChange={(e) => setSearxngUrl(e.target.value)}
                helperText={t.mcpSearxngUrlHelp}
                required
              />
              <McpSecretField
                t={t}
                id="mcp-searxng-auth"
                label={t.mcpSearxngAuthHeaderLabel}
                stored={stored.searxng_auth_header_set === true}
                state={searxngAuth}
                onChange={setSearxngAuth}
              />
            </>
          )}
          {provider === 'brave' && (
            <McpSecretField
              t={t}
              id="mcp-brave-key"
              label={t.mcpBraveApiKeyLabel}
              stored={stored.brave_api_key_set === true}
              state={braveKey}
              onChange={setBraveKey}
            />
          )}
          <SelectField
            id="mcp-filter-mode"
            label={t.mcpFilterModeLabel}
            value={filterMode}
            onChange={(e) => setFilterMode(e.target.value)}
            fullWidth
          >
            <option value="allowlist">{t.mcpFilterAllowlist}</option>
            <option value="blocklist">{t.mcpFilterBlocklist}</option>
          </SelectField>
          {filterMode === 'allowlist' && domainList.length === 0 && (
            <Alert severity="warning" data-testid="mcp-allowlist-warning">
              {t.mcpAllowlistEmptyWarning}
            </Alert>
          )}
          <Field
            id="mcp-domains"
            label={t.mcpDomainsLabel}
            value={domains}
            onChange={(e) => setDomains(e.target.value)}
            helperText={t.mcpDomainsHelp}
            multiline
            minRows={3}
          />
          <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
            <Field
              id="mcp-max-results"
              type="number"
              label={t.mcpMaxResultsLabel}
              value={maxResults}
              onChange={(e) => setMaxResults(e.target.value)}
              inputProps={{ min: 1, max: 20, step: 1 }}
            />
            <Field
              id="mcp-fetch-kib"
              type="number"
              label={t.mcpFetchMaxKiBLabel}
              value={fetchKib}
              onChange={(e) => setFetchKib(e.target.value)}
              inputProps={{ min: MIN_FETCH_KIB, max: MAX_FETCH_KIB, step: 1 }}
            />
          </Box>
        </>
      ) : isContainer ? (
        <McpContainerFields
          t={t}
          draft={container}
          onChange={setContainer}
          containers={containers}
          creating={creating}
        />
      ) : (
        <>
          <Field
            id="mcp-images-models"
            label={t.mcpImagesModelsLabel}
            value={models}
            onChange={(e) => setModels(e.target.value)}
            helperText={t.mcpImagesModelsHelp}
            multiline
            minRows={2}
          />
          <Field
            id="mcp-images-default-model"
            label={t.mcpImagesDefaultModelLabel}
            value={defaultModel}
            onChange={(e) => setDefaultModel(e.target.value)}
            helperText={t.mcpImagesDefaultModelHelp}
          />
        </>
      )}
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <Field
          id="mcp-calls-per-minute"
          type="number"
          label={t.mcpCallsPerMinuteLabel}
          value={callsPerMinute}
          onChange={(e) => setCallsPerMinute(e.target.value)}
          inputProps={{ min: 1, max: 600, step: 1 }}
        />
        <SelectField
          id="mcp-approval"
          label={t.mcpApprovalLabel}
          value={approval}
          onChange={(e) => setApproval(e.target.value)}
          helperText={t.mcpApprovalHelp}
        >
          <option value="auto">{t.mcpApprovalAuto}</option>
          <option value="required">{t.mcpApprovalRequired}</option>
        </SelectField>
      </Box>
      {isContainer &&
        (container.containerId !== '' || !creating) &&
        !containerDraftValid(container, creating) && (
          <Typography variant="caption" color="error" data-testid="mcp-container-invalid">
            {t.mcpContainerInvalid}
          </Typography>
        )}
      {!numbersValid && (
        <Typography variant="caption" color="error">
          {t.mcpSettingsInvalidNumber}
        </Typography>
      )}

      {isWebSearch && (
        <Box sx={{ display: 'grid', gap: 1 }}>
          <Box>
            <Button
              type="button"
              variant="outlined"
              disabled={!server || testing || !settingsReady}
              onClick={() => void runTest()}
            >
              {t.mcpTestButton}
            </Button>
          </Box>
          <Typography variant="caption" color="text.secondary">
            {server ? t.mcpTestHelp : t.mcpTestSaveFirst}
          </Typography>
          {testResult && (
            <Alert severity={testResult.ok ? 'success' : 'warning'} data-testid="mcp-test-result">
              {testResult.ok
                ? t.mcpTestOk
                : t.mcpTestFailed(mcpTestErrorLabel(t, testResult.error_code))}
            </Alert>
          )}
        </Box>
      )}

      {error && <Alert severity="error">{error}</Alert>}
      <Box sx={{ display: 'flex', gap: 1 }}>
        <Button
          type="button"
          variant="contained"
          disabled={busy || !nameOk || !settingsReady}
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
