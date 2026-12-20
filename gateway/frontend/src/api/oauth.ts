// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, request, requestNoContent } from './transport';

// One of the user's tokens the consent page offers as the parent of an OAuth
// connection (active, gateway:use, with MCP access).
export type OAuthParentToken = {
  id: string;
  name: string;
  mcp_access: string;
  project_name?: string;
  expires_at?: string;
  // Whether the token's effective MCP set holds the requested server (any server
  // for the aggregate /mcp). A candidate that does not is still valid (its
  // selection can change later, and the parent is read live), but the
  // connection would answer 404 until it does.
  covers_resource: boolean;
};

// What the consent page shows (GET /api/portal/oauth/requests/{id}): the
// client, the host it redirects to, the resource (server_slug empty for the
// aggregate /mcp) and the parent-token candidates.
export type OAuthConsentRequest = {
  request_id: string;
  client_id: string;
  client_name: string;
  redirect_host: string;
  resource: string;
  server_slug?: string;
  server_name?: string;
  parent_tokens: OAuthParentToken[];
  expires_at: string;
};

// One connected application (a grant) as its user and the parent token see it.
export type OAuthGrant = {
  id: string;
  client_id: string;
  client_name: string;
  redirect_host: string;
  resource: string;
  parent_token_id: string;
  parent_token_name: string;
  created_at: string;
  last_used_at: string;
};

const requestPath = (id: string) => `/api/portal/oauth/requests/${encodeURIComponent(id)}`;

export function oauthApi(fetcher: Fetcher) {
  return {
    oauthConsentRequest: (id: string) => request<OAuthConsentRequest>(fetcher, requestPath(id)),
    // The answer carries where the browser goes next: the client's redirect with
    // the code (allow) or with access_denied (deny).
    decideOAuthConsent: (id: string, body: { allow: boolean; parent_token_id: string }) =>
      request<{ redirect_url: string }>(fetcher, `${requestPath(id)}/decision`, {
        method: 'POST',
        body,
      }),
    myOAuthGrants: () =>
      request<{ data: OAuthGrant[] }>(fetcher, '/api/portal/me/oauth-grants').then((r) => r.data),
    deleteMyOAuthGrant: (id: string) =>
      requestNoContent(fetcher, `/api/portal/me/oauth-grants/${encodeURIComponent(id)}`, {
        method: 'DELETE',
      }),
    tokenOAuthGrants: (tokenId: string) =>
      request<{ data: OAuthGrant[] }>(
        fetcher,
        `/api/portal/tokens/${encodeURIComponent(tokenId)}/oauth-grants`,
      ).then((r) => r.data),
  };
}
