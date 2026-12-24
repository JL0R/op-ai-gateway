// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback } from 'react';
import type { PortalApi, Translation } from '../shared/types';
import { useChatStore } from '../chat/ChatStore';
import { FileProjectView } from './FileProjectView';

/**
 * The Projects view as the portal mounts it: the page plus its two ties to the chat store. A
 * change to a project or its members re-reads the sidebar's project sections and the chat list,
 * and opening a shared chat selects it and switches to the chat view.
 */
export function FileProjectsPage({
  t,
  api,
  userId,
  inviteToken,
  onInviteHandled,
  onOpenChatView,
}: Readonly<{
  t: Translation;
  api: PortalApi;
  userId: string;
  inviteToken: string | null;
  onInviteHandled: () => void;
  onOpenChatView: () => void;
}>) {
  const { refreshChats, refreshFileProjects, selectChat } = useChatStore();
  const onChanged = useCallback(() => {
    refreshFileProjects();
    refreshChats();
  }, [refreshFileProjects, refreshChats]);
  return (
    <FileProjectView
      t={t}
      api={api}
      userId={userId}
      inviteToken={inviteToken}
      onInviteHandled={onInviteHandled}
      onChanged={onChanged}
      onOpenChat={(chatId) => {
        selectChat(chatId);
        onOpenChatView();
      }}
    />
  );
}
