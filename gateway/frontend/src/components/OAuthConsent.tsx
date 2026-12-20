// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { Alert, Box, Button, Link, Paper, Typography } from '@mui/material';
import { PortalApiError } from '../api';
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
  // A single candidate is preselected; with several the user chooses. A choice the (re)fetched
  // request no longer offers does not count.
  const chosenOffered = candidates.some((c) => c.id === chosen) ? chosen : '';
  const parentId = chosenOffered || (candidates.length === 1 ? candidates[0].id : '');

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
      } else if (err instanceof PortalApiError && err.code === 'mcp.module_disabled') {
        setError(t.oauthConsentModuleDisabled);
      } else {
        setError(formatPortalError(err, t));
      }
      setBusy(false);
    }
  }

  const gone = request.error instanceof PortalApiError && request.error.status === 404;
  // The consent routes answer 409 mcp.module_disabled while MCP is off; the shared label speaks
  // to an administrator, this page to the user connecting an application.
  const moduleOff =
    request.error instanceof PortalApiError && request.error.code === 'mcp.module_disabled';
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
    body = (
      <Alert severity="error" role="alert">
        {gone && t.oauthConsentRequestGone}
        {moduleOff && t.oauthConsentModuleDisabled}
        {!gone && !moduleOff && formatPortalError(request.error, t)}
      </Alert>
    );
  } else if (!data) {
    body = (
      <Typography role="status" variant="body2" color="text.secondary">
        {t.oauthConsentLoading}
      </Typography>
    );
  } else {
    const resourceLabel = data.server_name || t.oauthConsentResourceAggregate;
    const parent = candidates.find((c) => c.id === parentId);
    let coverageHint = '';
    if (parent && !parent.covers_resource) {
      coverageHint = data.server_slug
        ? t.oauthConsentNotCovering(data.server_name || data.server_slug)
        : t.oauthConsentNoServers;
    }
    body = (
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
              <Button color="inherit" size="small" onClick={() => void request.reload()}>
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
            onChange={(e) => setChosen(e.target.value)}
            helperText={t.oauthConsentParentNote}
          >
            <option value="" disabled>
              —
            </option>
            {candidates.map((c) => {
              const name = c.project_name ? `${c.name} (${c.project_name})` : c.name;
              return (
                <option key={c.id} value={c.id}>
                  {c.covers_resource ? name : `${name} · ${t.oauthConsentNotCoveringMark}`}
                </option>
              );
            })}
          </SelectField>
        )}
        {coverageHint && <Alert severity="warning">{coverageHint}</Alert>}
        {error && (
          <Alert severity="error" role="alert">
            {error}
          </Alert>
        )}
        <Box sx={{ display: 'flex', gap: 1.5 }}>
          <Button
            variant="contained"
            disabled={busy || parentId === ''}
            onClick={() => void decide(true)}
          >
            {t.oauthConsentAllow}
          </Button>
          <Button
            variant="outlined"
            color="secondary"
            disabled={busy}
            onClick={() => void decide(false)}
          >
            {t.oauthConsentDeny}
          </Button>
        </Box>
      </Box>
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
