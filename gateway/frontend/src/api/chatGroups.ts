// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The chat-group routes (a user's named sets of chats that share one file area).
// A user's own groups, and the groups of a file project (project_id), which share
// that project's area. Every call answers 409 while the files module is off.

import { buildQueryString, type Fetcher, request, requestNoContent } from './transport';

export interface ChatGroup {
  id: string;
  name: string;
  chat_ids: string[];
}

export function chatGroupsApi(fetcher: Fetcher) {
  return {
    // projectId lists a project's groups instead of the caller's own.
    listChatGroups: (projectId?: string) =>
      request<{ data: ChatGroup[] }>(
        fetcher,
        `/api/portal/chat-groups${buildQueryString({ project_id: projectId })}`,
      ),
    // 400 chat_groups.name_invalid, 409 chat_groups.name_taken. projectId makes it a
    // group of that file project.
    createChatGroup: (name: string, projectId?: string) =>
      request<ChatGroup>(fetcher, '/api/portal/chat-groups', {
        method: 'POST',
        body: { name, ...(projectId ? { project_id: projectId } : {}) },
      }),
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
