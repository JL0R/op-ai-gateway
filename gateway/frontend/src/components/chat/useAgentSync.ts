// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import type { ChatSyncState } from '../../api';
import type { AgentChatApi } from './useAgentChat';

// How often the status bar asks for the sync state of a live session's file roots.
export const AGENT_SYNC_POLL_MS = 10_000;

// The sync state per file root of the agent chat's live instance, read now and every
// AGENT_SYNC_POLL_MS while the session is live; empty otherwise. A failed read keeps the last
// state: the sync state is a hint, never a reason for an error toast.
export function useAgentSync(
  api: AgentChatApi,
  chatId: string | null,
  live: boolean,
): ChatSyncState[] {
  const [sync, setSync] = useState<ChatSyncState[]>([]);
  const read = api.chatSync;
  useEffect(() => {
    if (!chatId || !live || !read) {
      setSync([]);
      return;
    }
    let stopped = false;
    const poll = () => {
      read(chatId).then(
        (states) => {
          if (!stopped) setSync(states);
        },
        () => {},
      );
    };
    poll();
    const id = setInterval(poll, AGENT_SYNC_POLL_MS);
    return () => {
      stopped = true;
      clearInterval(id);
    };
  }, [chatId, live, read]);
  return sync;
}
