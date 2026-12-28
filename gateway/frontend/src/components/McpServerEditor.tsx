// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState, type ReactNode } from 'react';
import { Alert, Box, Button, Checkbox, FormControlLabel, Typography } from '@mui/material';
import type {
  McpServer,
  McpServerKind,
  McpServerRequest,
  McpTestResult,
  ModelOption,
  WorkloadContainer,
} from '../api';
import type { PortalApi, Translation } from './shared/types';
import { Field } from './shared/Field';
import { useToast } from './shared/ToastProvider';
import { SelectField } from './shared/SelectField';
import { formatDate, formatPortalError } from './shared/format';
import { McpSecretField, secretValue, untouched, type SecretState } from './McpSecretField';
import { mcpKindLabel, mcpTestErrorLabel } from './shared/mcpLabels';
import { McpImagesFields, mcpImageWarningText, type ImagesDraft } from './McpImagesFields';
import {
  McpContainerFields,
  containerDraftSettings,
  containerDraftValid,
  initialContainerDraft,
  type McpContainerDraft,
} from './McpContainerFields';

export type McpServerEditorApi = Pick<
  PortalApi,
  | 'createMcpServer'
  | 'updateMcpServer'
  | 'testMcpServer'
  | 'listWorkloadContainers'
  | 'manageModels'
>;

type Settings = Record<string, unknown>;

const DEFAULT_MAX_RESULTS = 8;
const DEFAULT_FETCH_KIB = 5 * 1024;
const MIN_FETCH_KIB = 64;
const MAX_FETCH_KIB = 20 * 1024;
const DEFAULT_CALLS_PER_MINUTE = 30;
const MAX_DOMAINS = 200;
const ALL_KINDS: readonly McpServerKind[] = [
  'builtin_web_search',
  'builtin_images',
  'builtin_files',
  'container',
];
// A holder of the workload right (not an admin) creates container servers only.
const CONTAINER_ONLY: readonly McpServerKind[] = ['container'];

// The approval a kind starts with (mcpconf.defaultApproval): containers and the
// file tools ask, the other built-ins run without asking.
function defaultApproval(kind: McpServerKind): string {
  return kind === 'container' || kind === 'builtin_files' ? 'required' : 'auto';
}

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

// The web-search kind's form state.
type WebSearchDraft = {
  provider: string;
  searxngUrl: string;
  searxngAuth: SecretState;
  braveKey: SecretState;
  filterMode: string;
  domains: string;
  maxResults: string;
  fetchKib: string;
};

// The stored fetch limit as loaded (0: none) and the KiB the form shows for it ('' for none).
function storedFetch(stored: Settings): { bytes: number; kib: string } {
  const bytes = typeof stored.fetch_max_bytes === 'number' ? stored.fetch_max_bytes : 0;
  return { bytes, kib: bytes ? String(Math.round(bytes / 1024)) : '' };
}

function initialWebSearchDraft(stored: Settings): WebSearchDraft {
  return {
    provider: str(stored, 'provider', 'searxng'),
    searxngUrl: str(stored, 'searxng_url'),
    searxngAuth: untouched,
    braveKey: untouched,
    filterMode: str(stored, 'filter_mode', 'allowlist'),
    domains: strList(stored, 'domains').join('\n'),
    maxResults: numText(stored, 'max_results', DEFAULT_MAX_RESULTS),
    fetchKib: storedFetch(stored).kib || String(DEFAULT_FETCH_KIB),
  };
}

function initialImagesDraft(stored: Settings): ImagesDraft {
  return {
    models: strList(stored, 'models'),
    defaultModel: str(stored, 'default_model'),
  };
}

function webSearchNumbersValid(d: WebSearchDraft): boolean {
  return (
    wholeInRange(d.maxResults, 1, 20) &&
    wholeInRange(d.fetchKib, MIN_FETCH_KIB, MAX_FETCH_KIB) &&
    lines(d.domains).length <= MAX_DOMAINS
  );
}

// Whether the settings of the kind are complete enough to save or test (the numbers aside).
function kindSettingsReady(
  kind: McpServerKind,
  webSearch: WebSearchDraft,
  container: McpContainerDraft,
  creating: boolean,
): boolean {
  if (kind === 'builtin_web_search') {
    return webSearch.provider !== 'searxng' || webSearch.searxngUrl.trim() !== '';
  }
  if (kind === 'container') return containerDraftValid(container, creating);
  return true;
}

function webSearchSettings(d: WebSearchDraft, stored: Settings): Settings {
  const fetch = storedFetch(stored);
  const out: Settings = {
    provider: d.provider,
    // Only the selected provider's settings are sent, so a hidden field cannot
    // block the save. The other provider's URL is sent empty, but its secret is
    // left out of the body, and an absent secret key keeps the stored value: a
    // stored Brave key or SearXNG header survives a provider switch, so switching
    // back needs no re-entry.
    searxng_url: d.provider === 'searxng' ? d.searxngUrl.trim() : '',
    filter_mode: d.filterMode,
    domains: lines(d.domains),
    max_results: Number(d.maxResults),
    fetch_max_bytes:
      d.fetchKib === fetch.kib && fetch.bytes ? fetch.bytes : Number(d.fetchKib) * 1024,
  };
  const auth = d.provider === 'searxng' ? secretValue(d.searxngAuth) : undefined;
  if (auth !== undefined) out.searxng_auth_header = auth;
  const key = d.provider === 'brave' ? secretValue(d.braveKey) : undefined;
  if (key !== undefined) out.brave_api_key = key;
  return out;
}

function imagesSettings(d: ImagesDraft): Settings {
  const models: string[] = [];
  for (const id of d.models) {
    if (id.trim() !== '') models.push(id.trim());
  }
  return { models, default_model: d.defaultModel.trim() };
}

// The settings body: keys this form does not know are kept (a newer server may
// add some), but the masked *_set flags are never echoed back.
function buildSettings(
  stored: Settings,
  callsPerMinute: string,
  approval: string,
  kindSettings: Settings,
): Settings {
  const out: Settings = {};
  for (const [k, v] of Object.entries(stored)) {
    if (!k.endsWith('_set')) out[k] = v;
  }
  out.calls_per_minute = Number(callsPerMinute);
  out.approval = approval;
  return Object.assign(out, kindSettings);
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
  // Container and files servers default to approval (the other built-ins to auto).
  const [approval, setApproval] = useState(
    str(stored, 'approval', server ? defaultApproval(server.kind) : 'auto'),
  );
  // Web search and images: how a save_to into the file area is checked.
  const [saveTo, setSaveTo] = useState(str(stored, 'save_to', 'files_rules'));
  // Container kind.
  const [container, setContainer] = useState(() => initialContainerDraft(server));
  const [containers, setContainers] = useState<WorkloadContainer[]>([]);
  const [callsPerMinute, setCallsPerMinute] = useState(
    numText(stored, 'calls_per_minute', DEFAULT_CALLS_PER_MINUTE),
  );
  const [webSearch, setWebSearch] = useState(() => initialWebSearchDraft(stored));
  const [images, setImages] = useState(() => initialImagesDraft(stored));
  // The gateway's model listing for the image model suggestions; null until
  // read and when it cannot be (the fields then work as plain inputs).
  const [listing, setListing] = useState<ModelOption[] | null>(null);
  const { showInfo } = useToast();

  const [busy, setBusy] = useState(false);
  const [testing, setTesting] = useState(false);
  const [error, setError] = useState('');
  const [testResult, setTestResult] = useState<McpTestResult | null>(null);

  const isWebSearch = kind === 'builtin_web_search';
  const isContainer = kind === 'container';
  // The kinds whose tools can save a result into the file area.
  const savesFiles = isWebSearch || kind === 'builtin_images';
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

  // The image kind suggests the gateway's models; a failed read is not shown.
  const isImages = kind === 'builtin_images';
  useEffect(() => {
    if (!isImages) return;
    let cancelled = false;
    api
      .manageModels()
      .then((res) => {
        if (!cancelled) setListing(res.data);
      })
      .catch(() => {
        if (!cancelled) setListing(null);
      });
    return () => {
      cancelled = true;
    };
  }, [isImages, api]);

  // The saved images server may carry model warnings; they never block the save.
  function noteWarnings(saved: McpServer) {
    const found = saved.warnings ?? [];
    if (found.length === 0) return;
    showInfo(
      [
        t.mcpImageWarningsSaved(found.length),
        ...found.map((w) => `${w.model}: ${mcpImageWarningText(t, w.code)}`),
      ].join('\n'),
    );
  }

  const numbersValid =
    wholeInRange(callsPerMinute, 1, 600) && (!isWebSearch || webSearchNumbersValid(webSearch));
  const settingsReady = numbersValid && kindSettingsReady(kind, webSearch, container, creating);
  const nameOk = server !== null || slug.trim() !== '';

  function settings(): Settings {
    let kindSettings: Settings;
    if (isWebSearch) kindSettings = webSearchSettings(webSearch, stored);
    else if (isContainer) kindSettings = containerDraftSettings(container);
    else if (kind === 'builtin_images') kindSettings = imagesSettings(images);
    // The files kind has only the common settings.
    else kindSettings = {};
    if (savesFiles) kindSettings.save_to = saveTo;
    return buildSettings(stored, callsPerMinute, approval, kindSettings);
  }

  async function save() {
    setBusy(true);
    setError('');
    try {
      const common = {
        name: name.trim(),
        description: description.trim(),
        enabled,
        settings: settings(),
      };
      if (server) {
        const body: McpServerRequest = common;
        noteWarnings(await api.updateMcpServer(server.id, body));
        onDone();
      } else {
        const created = await api.createMcpServer({
          ...common,
          slug: slug.trim(),
          kind,
          ...(isContainer ? { container_id: container.containerId } : {}),
        });
        noteWarnings(created);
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
      setTestResult(await api.testMcpServer(server.id, settings()));
    } catch (err) {
      setError(formatPortalError(err, t));
    } finally {
      setTesting(false);
    }
  }

  return (
    <Box sx={{ display: 'grid', gap: 2 }}>
      {server ? (
        <Typography variant="body2" color="text.secondary">
          {mcpKindLabel(t, server.kind)} · <code>{server.slug}</code>
        </Typography>
      ) : (
        <McpKindSlugFields
          t={t}
          kinds={isAdmin ? ALL_KINDS : CONTAINER_ONLY}
          kind={kind}
          onKind={(next) => {
            setKind(next);
            // The approval default follows the kind (container, files: required).
            setApproval(defaultApproval(next));
          }}
          slug={slug}
          onSlug={setSlug}
        />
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
      <McpKindFields
        t={t}
        kind={kind}
        stored={stored}
        blockedAt={server?.provider_blocked_at}
        webSearch={webSearch}
        onWebSearch={setWebSearch}
        container={container}
        onContainer={setContainer}
        containers={containers}
        creating={creating}
        images={images}
        onImages={setImages}
        listing={listing}
      />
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
      {savesFiles && (
        <SelectField
          id="mcp-save-to"
          label={t.mcpSaveToLabel}
          value={saveTo}
          onChange={(e) => setSaveTo(e.target.value)}
          helperText={saveTo === 'area_rights' ? t.mcpSaveToAreaRightsHelp : undefined}
          fullWidth
        >
          <option value="files_rules">{t.mcpSaveToFilesRules}</option>
          <option value="area_rights">{t.mcpSaveToAreaRights}</option>
        </SelectField>
      )}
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
        <McpTestPanel
          t={t}
          saved={server !== null}
          disabled={!server || testing || !settingsReady}
          result={testResult}
          onTest={() => void runTest()}
        />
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

// The create form's kind picker and slug (both fixed once the server exists).
function McpKindSlugFields({
  t,
  kinds,
  kind,
  onKind,
  slug,
  onSlug,
}: Readonly<{
  t: Translation;
  kinds: readonly McpServerKind[];
  kind: McpServerKind;
  onKind: (next: McpServerKind) => void;
  slug: string;
  onSlug: (next: string) => void;
}>) {
  return (
    <>
      <SelectField
        id="mcp-server-kind"
        label={t.mcpServerKindLabel}
        value={kind}
        onChange={(e) => onKind(e.target.value as McpServerKind)}
        fullWidth
      >
        {kinds.map((k) => (
          <option key={k} value={k}>
            {mcpKindLabel(t, k)}
          </option>
        ))}
      </SelectField>
      <Field
        id="mcp-server-slug"
        label={t.mcpServerSlugLabel}
        value={slug}
        onChange={(e) => onSlug(e.target.value)}
        helperText={t.mcpServerSlugHelp}
        required
      />
    </>
  );
}

// The settings form of the selected kind.
function McpKindFields({
  t,
  kind,
  stored,
  blockedAt,
  webSearch,
  onWebSearch,
  container,
  onContainer,
  containers,
  creating,
  images,
  onImages,
  listing,
}: Readonly<{
  t: Translation;
  kind: McpServerKind;
  stored: Settings;
  blockedAt?: string;
  webSearch: WebSearchDraft;
  onWebSearch: (next: WebSearchDraft) => void;
  container: McpContainerDraft;
  onContainer: (next: McpContainerDraft) => void;
  containers: WorkloadContainer[];
  creating: boolean;
  images: ImagesDraft;
  onImages: (next: ImagesDraft) => void;
  listing: ModelOption[] | null;
}>): ReactNode {
  if (kind === 'builtin_web_search') {
    return (
      <McpWebSearchFields
        t={t}
        draft={webSearch}
        onChange={onWebSearch}
        stored={stored}
        blockedAt={blockedAt}
      />
    );
  }
  if (kind === 'container') {
    return (
      <McpContainerFields
        t={t}
        draft={container}
        onChange={onContainer}
        containers={containers}
        creating={creating}
      />
    );
  }
  if (kind === 'builtin_files') {
    return (
      <Typography variant="body2" color="text.secondary" data-testid="mcp-files-help">
        {t.mcpFilesHelp}
      </Typography>
    );
  }
  return <McpImagesFields t={t} draft={images} onChange={onImages} listing={listing} />;
}

function McpWebSearchFields({
  t,
  draft,
  onChange,
  stored,
  blockedAt,
}: Readonly<{
  t: Translation;
  draft: WebSearchDraft;
  onChange: (next: WebSearchDraft) => void;
  stored: Settings;
  // When the DuckDuckGo provider last answered with a block, if ever.
  blockedAt?: string;
}>) {
  const set = (patch: Partial<WebSearchDraft>) => onChange({ ...draft, ...patch });
  const domainList = lines(draft.domains);
  return (
    <>
      <SelectField
        id="mcp-provider"
        label={t.mcpProviderLabel}
        value={draft.provider}
        onChange={(e) => set({ provider: e.target.value })}
        fullWidth
      >
        <option value="searxng">{t.mcpProviderSearxng}</option>
        <option value="brave">{t.mcpProviderBrave}</option>
        <option value="duckduckgo">{t.mcpProviderDuckDuckGo}</option>
      </SelectField>
      {draft.provider === 'duckduckgo' && (
        <Alert severity="warning" data-testid="mcp-duckduckgo-warning">
          {t.mcpDuckDuckGoWarning}
          {blockedAt && (
            <Box component="span" sx={{ display: 'block', mt: 0.5 }}>
              {t.mcpProviderBlockedAt(formatDate(blockedAt, blockedAt))}
            </Box>
          )}
        </Alert>
      )}
      {draft.provider === 'searxng' && (
        <>
          <Field
            id="mcp-searxng-url"
            label={t.mcpSearxngUrlLabel}
            value={draft.searxngUrl}
            onChange={(e) => set({ searxngUrl: e.target.value })}
            helperText={t.mcpSearxngUrlHelp}
            required
          />
          <McpSecretField
            t={t}
            id="mcp-searxng-auth"
            label={t.mcpSearxngAuthHeaderLabel}
            stored={stored.searxng_auth_header_set === true}
            state={draft.searxngAuth}
            onChange={(searxngAuth) => set({ searxngAuth })}
          />
        </>
      )}
      {draft.provider === 'brave' && (
        <McpSecretField
          t={t}
          id="mcp-brave-key"
          label={t.mcpBraveApiKeyLabel}
          stored={stored.brave_api_key_set === true}
          state={draft.braveKey}
          onChange={(braveKey) => set({ braveKey })}
        />
      )}
      <SelectField
        id="mcp-filter-mode"
        label={t.mcpFilterModeLabel}
        value={draft.filterMode}
        onChange={(e) => set({ filterMode: e.target.value })}
        fullWidth
      >
        <option value="allowlist">{t.mcpFilterAllowlist}</option>
        <option value="blocklist">{t.mcpFilterBlocklist}</option>
      </SelectField>
      {draft.filterMode === 'allowlist' && domainList.length === 0 && (
        <Alert severity="warning" data-testid="mcp-allowlist-warning">
          {t.mcpAllowlistEmptyWarning}
        </Alert>
      )}
      <Field
        id="mcp-domains"
        label={t.mcpDomainsLabel}
        value={draft.domains}
        onChange={(e) => set({ domains: e.target.value })}
        helperText={t.mcpDomainsHelp}
        multiline
        minRows={3}
      />
      <Box sx={{ display: 'grid', gap: 2, gridTemplateColumns: { sm: '1fr 1fr' } }}>
        <Field
          id="mcp-max-results"
          type="number"
          label={t.mcpMaxResultsLabel}
          value={draft.maxResults}
          onChange={(e) => set({ maxResults: e.target.value })}
          inputProps={{ min: 1, max: 20, step: 1 }}
        />
        <Field
          id="mcp-fetch-kib"
          type="number"
          label={t.mcpFetchMaxKiBLabel}
          value={draft.fetchKib}
          onChange={(e) => set({ fetchKib: e.target.value })}
          inputProps={{ min: MIN_FETCH_KIB, max: MAX_FETCH_KIB, step: 1 }}
        />
      </Box>
    </>
  );
}

// The connection test of a saved web-search server, with the settings as edited.
function McpTestPanel({
  t,
  saved,
  disabled,
  result,
  onTest,
}: Readonly<{
  t: Translation;
  saved: boolean;
  disabled: boolean;
  result: McpTestResult | null;
  onTest: () => void;
}>) {
  return (
    <Box sx={{ display: 'grid', gap: 1 }}>
      <Box>
        <Button type="button" variant="outlined" disabled={disabled} onClick={onTest}>
          {t.mcpTestButton}
        </Button>
      </Box>
      <Typography variant="caption" color="text.secondary">
        {saved ? t.mcpTestHelp : t.mcpTestSaveFirst}
      </Typography>
      {result && (
        <Alert severity={result.ok ? 'success' : 'warning'} data-testid="mcp-test-result">
          {result.ok ? t.mcpTestOk : t.mcpTestFailed(mcpTestErrorLabel(t, result.error_code))}
        </Alert>
      )}
    </Box>
  );
}
