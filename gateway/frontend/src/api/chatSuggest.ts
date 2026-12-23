// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { type Fetcher, request } from './transport';

export type ChatSuggestTurn = { role: 'user' | 'assistant'; text: string };

export type ChatSuggestArgs = {
  model: string;
  prefix: string;
  suffix: string;
  history: ChatSuggestTurn[];
  runAsTokenId?: string;
};

// The prompt-suggestion (ghost text) endpoint. request<T> only throws a
// PortalApiError; it never reacts to a 401 itself. The portal's session-expired
// handling lives in the callers that check err.status === 401 (App.tsx
// loadPortalData), so this client deliberately keeps using request<T> and the
// suggest hook must treat 401/403 as a plain suggestion failure: the backend
// may relay an upstream credential error with that status.
export function chatSuggestApi(fetcher: Fetcher) {
  return {
    async suggest(args: ChatSuggestArgs, signal: AbortSignal): Promise<string> {
      const headers: Record<string, string> = {};
      if (args.runAsTokenId) headers['X-OP-Run-As-Token'] = args.runAsTokenId;
      const res = await request<{ suggestion?: string }>(fetcher, '/api/portal/chat-suggest', {
        method: 'POST',
        body: {
          model: args.model,
          prefix: args.prefix,
          suffix: args.suffix,
          history: args.history,
        },
        headers,
        signal,
      });
      return typeof res.suggestion === 'string' ? res.suggestion : '';
    },
  };
}
