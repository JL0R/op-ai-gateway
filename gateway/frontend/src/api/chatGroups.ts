// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The chat-group routes (a user's named sets of chats that share one file area).
// No portal view uses them in phase 1; the client exists for the file panel of a
// later phase. Every call answers 409 while the files module is off.

import { type Fetcher, request, requestNoContent } from './transport';

export interface ChatGroup {
  id: string;
  name: string;
  chat_ids: string[];
}

export function chatGroupsApi(fetcher: Fetcher) {
  return {
    listChatGroups: () => request<{ data: ChatGroup[] }>(fetcher, '/api/portal/chat-groups'),
    // 400 chat_groups.name_invalid, 409 chat_groups.name_taken.
    createChatGroup: (name: string) =>
      request<ChatGroup>(fetcher, '/api/portal/chat-groups', { method: 'POST', body: { name } }),
    renameChatGroup: (id: string, name: string) =>
      request<ChatGroup>(fetcher, `/api/portal/chat-groups/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        body: { name },
      }),
    deleteChatGroup: (id: string) =>
      requestNoContent(fetcher, `/api/portal/chat-groups/${encodeURIComponent(id)}`, {
        method: 'DELETE',
      }),
    // Replaces the group's chats; 404 chat_groups.chat_not_found for a foreign chat.
    setChatGroupChats: (id: string, chatIds: string[]) =>
      requestNoContent(fetcher, `/api/portal/chat-groups/${encodeURIComponent(id)}/chats`, {
        method: 'PUT',
        body: { chat_ids: chatIds },
      }),
  };
}
