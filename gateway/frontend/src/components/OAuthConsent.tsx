// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { Alert, Box, Button, Link, Paper, Typography } from '@mui/material';
import { PortalApiError, type OAuthConsentRequest, type OAuthParentToken } from '../api';
import type { Locale } from '../i18n';
import type { PortalApi, Translation } from './shared/types';
import { formatPortalError } from './shared/format';
import { useLatestFetch } from './shared/useLatestFetch';
import { SelectField } from './shared/SelectField';
import { LanguageMenu } from './shared/LanguageMenu';
import { Brand } from '../theme/Brand';
import { useThemeControls } from '../theme/useThemeControls';

// The page the portal's own login ends on after /oauth/authorize sent the
// browser here (MCP Gateway §17.4). It renders only once a session exists (App shows
// the login first and stays on this path), and it never renders inside a frame
// (the server sends frame-ancestors 'none').
export function OAuthConsent({
  t,
  api,
  requestId,
  locale,
  onSelectLocale,
  navigate = (url) => window.location.assign(url),
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'oauthConsentRequest' | 'decideOAuthConsent'>;
  requestId: string;
  locale: Locale;
  onSelectLocale: (l: Locale) => void;
  // Where the browser goes after the decision; tests replace it.
  navigate?: (url: string) => void;
}>) {
  const { brand, productName } = useThemeControls();
  const request = useLatestFetch(
    () =>
      requestId
        ? api.oauthConsentRequest(requestId)
        : Promise.reject(new PortalApiError(404, 'oauth.request_not_found', 'missing request')),
    [api, requestId],
  );
  const [chosen, setChosen] = useState('');
  const [busy, setBusy] = useState(false);
  const [redirecting, setRedirecting] = useState(false);
  const [error, setError] = useState('');
  // The request was decided, expired or never existed when the decision was sent: nothing is
  // left to decide, so the page says so instead of offering the buttons again.
  const [decidedGone, setDecidedGone] = useState(false);

  const data = request.data;
  // The tokens that can use the requested server come first (a stable sort keeps the backend's
  // order within each half).
  const candidates = [...(data?.parent_tokens ?? [])].sort(
    (a, b) => Number(b.covers_resource) - Number(a.covers_resource),
  );
  const parentId = preselectedParent(candidates, chosen);

  async function decide(allow: boolean) {
    setBusy(true);
    setError('');
    try {
      const res = await api.decideOAuthConsent(requestId, {
        allow,
        parent_token_id: allow ? parentId : '',
      });
      setRedirecting(true);
      navigate(res.redirect_url);
    } catch (err) {
      if (err instanceof PortalApiError && err.code === 'oauth.request_not_found') {
        setDecidedGone(true);
      } else {
        setError(decideErrorMessage(err, t));
      }
      setBusy(false);
    }
  }

  let body;
  if (redirecting) {
    // A private-use redirect (vscode://…) leaves this page open: say that it can be closed.
    body = (
      <Box sx={{ display: 'grid', gap: 1 }}>
        <Typography role="status" variant="body2">
          {t.oauthConsentRedirecting}
        </Typography>
        <Typography variant="body2" color="text.secondary">
          {t.oauthConsentCloseTab}
        </Typography>
      </Box>
    );
  } else if (decidedGone) {
    body = (
      <Alert severity="error" role="alert">
        {t.oauthConsentRequestGone}
      </Alert>
    );
  } else if (request.status === 'error') {
    body = <RequestErrorAlert t={t} error={request.error} />;
  } else if (data) {
    body = (
      <ConsentForm
        t={t}
        data={data}
        candidates={candidates}
        parentId={parentId}
        onChoose={setChosen}
        onReload={() => void request.reload()}
        error={error}
        busy={busy}
        onDecide={(allow) => void decide(allow)}
      />
    );
  } else {
    body = (
      <Typography role="status" variant="body2" color="text.secondary">
        {t.oauthConsentLoading}
      </Typography>
    );
  }

  return (
    <Box
      sx={{
        minHeight: '100vh',
        display: 'flex',
        alignItems: 'center',
        justifyContent: 'center',
        p: 3,
        bgcolor: 'var(--page)',
      }}
    >
      <Paper sx={{ p: 3, width: 'min(520px, 100%)', display: 'grid', gap: 2 }}>
        <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between' }}>
          <Brand brand={brand} label={productName} />
          <LanguageMenu locale={locale} onSelect={onSelectLocale} t={t} />
        </Box>
        <Typography component="h1" variant="h5">
          {t.oauthConsentTitle}
        </Typography>
        {body}
      </Paper>
    </Box>
  );
}

// A single candidate is preselected; with several the user chooses. A choice the (re)fetched
// request no longer offers does not count.
function preselectedParent(candidates: readonly OAuthParentToken[], chosen: string): string {
  if (candidates.some((c) => c.id === chosen)) return chosen;
  return candidates.length === 1 ? candidates[0].id : '';
}

function decideErrorMessage(err: unknown, t: Translation): string {
  if (err instanceof PortalApiError && err.code === 'mcp.module_disabled') {
    return t.oauthConsentModuleDisabled;
  }
  return formatPortalError(err, t);
}

// The warning under a chosen parent token that cannot use the requested resource (yet).
function coverageHint(
  t: Translation,
  data: OAuthConsentRequest,
  parent: OAuthParentToken | undefined,
): string {
  if (!parent || parent.covers_resource) return '';
  return data.server_slug
    ? t.oauthConsentNotCovering(data.server_name || data.server_slug)
    : t.oauthConsentNoServers;
}

function candidateLabel(t: Translation, c: OAuthParentToken): string {
  const name = c.project_name ? `${c.name} (${c.project_name})` : c.name;
  return c.covers_resource ? name : `${name} · ${t.oauthConsentNotCoveringMark}`;
}

// The request could not be loaded.
function RequestErrorAlert({ t, error }: Readonly<{ t: Translation; error: unknown }>) {
  const gone = error instanceof PortalApiError && error.status === 404;
  // The consent routes answer 409 mcp.module_disabled while MCP is off; the shared label speaks
  // to an administrator, this page to the user connecting an application.
  const moduleOff = error instanceof PortalApiError && error.code === 'mcp.module_disabled';
  return (
    <Alert severity="error" role="alert">
      {gone && t.oauthConsentRequestGone}
      {moduleOff && t.oauthConsentModuleDisabled}
      {!gone && !moduleOff && formatPortalError(error, t)}
    </Alert>
  );
}

// The loaded request: what asks for access, the parent-token choice and the decision buttons.
function ConsentForm({
  t,
  data,
  candidates,
  parentId,
  onChoose,
  onReload,
  error,
  busy,
  onDecide,
}: Readonly<{
  t: Translation;
  data: OAuthConsentRequest;
  candidates: readonly OAuthParentToken[];
  parentId: string;
  onChoose: (id: string) => void;
  onReload: () => void;
  error: string;
  busy: boolean;
  onDecide: (allow: boolean) => void;
}>) {
  const resourceLabel = data.server_name || t.oauthConsentResourceAggregate;
  const hint = coverageHint(
    t,
    data,
    candidates.find((c) => c.id === parentId),
  );
  return (
    <Box sx={{ display: 'grid', gap: 2 }}>
      <Typography variant="body1">{t.oauthConsentIntro(data.client_name)}</Typography>
      <Box component="dl" sx={{ display: 'grid', gridTemplateColumns: 'auto 1fr', gap: 1, m: 0 }}>
        <Typography component="dt" variant="body2" color="text.secondary">
          {t.oauthConsentClientLabel}
        </Typography>
        <Typography component="dd" variant="body2" sx={{ m: 0, overflowWrap: 'anywhere' }}>
          {data.client_name}
        </Typography>
        <Typography component="dt" variant="body2" color="text.secondary">
          {t.oauthConsentRedirectHostLabel}
        </Typography>
        <Typography component="dd" variant="body2" sx={{ m: 0, overflowWrap: 'anywhere' }}>
          {data.redirect_host}
        </Typography>
        <Typography component="dt" variant="body2" color="text.secondary">
          {t.oauthConsentResourceLabel}
        </Typography>
        <Typography component="dd" variant="body2" sx={{ m: 0, overflowWrap: 'anywhere' }}>
          {resourceLabel}
          <Typography
            component="span"
            variant="caption"
            color="text.secondary"
            sx={{ display: 'block' }}
          >
            {data.resource}
          </Typography>
        </Typography>
      </Box>
      <Typography variant="caption" color="text.secondary">
        {t.oauthConsentClientHint}
      </Typography>
      {candidates.length === 0 ? (
        <Alert
          severity="warning"
          action={
            <Button color="inherit" size="small" onClick={onReload}>
              {t.oauthConsentReload}
            </Button>
          }
        >
          {t.oauthConsentNoToken}{' '}
          <Link href={import.meta.env.BASE_URL} target="_blank" rel="noreferrer">
            {t.oauthConsentCreateToken}
          </Link>
        </Alert>
      ) : (
        <SelectField
          id="oauth-parent-token"
          label={t.oauthConsentParentLabel}
          value={parentId}
          onChange={(e) => onChoose(e.target.value)}
          helperText={t.oauthConsentParentNote}
        >
          <option value="" disabled>
            —
          </option>
          {candidates.map((c) => (
            <option key={c.id} value={c.id}>
              {candidateLabel(t, c)}
            </option>
          ))}
        </SelectField>
      )}
      {hint && <Alert severity="warning">{hint}</Alert>}
      {error && (
        <Alert severity="error" role="alert">
          {error}
        </Alert>
      )}
      <Box sx={{ display: 'flex', gap: 1.5 }}>
        <Button
          variant="contained"
          disabled={busy || parentId === ''}
          onClick={() => onDecide(true)}
        >
          {t.oauthConsentAllow}
        </Button>
        <Button
          variant="outlined"
          color="secondary"
          disabled={busy}
          onClick={() => onDecide(false)}
        >
          {t.oauthConsentDeny}
        </Button>
      </Box>
    </Box>
  );
}
