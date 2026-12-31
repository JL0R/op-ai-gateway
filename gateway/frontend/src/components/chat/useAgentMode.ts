// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useState } from 'react';
import type { AgentTemplateRef } from '../../api';
import type { ChatStore } from './ChatStore';
import { agentModeOf } from './chatDerivations';

// The usable agent templates the model selector's second tab lists, fetched while the agent
// api is there. A failed fetch leaves the list empty.
function useUsableAgentTemplates(agentApi: ChatStore['agentApi']): AgentTemplateRef[] {
  const [templates, setTemplates] = useState<AgentTemplateRef[]>([]);
  useEffect(() => {
    if (!agentApi) return;
    let cancelled = false;
    agentApi
      .usableAgentTemplates()
      .then((rows: AgentTemplateRef[]) => {
        if (!cancelled) setTemplates(Array.isArray(rows) ? rows : []);
      })
      .catch(() => {
        if (!cancelled) setTemplates([]);
      });
    return () => {
      cancelled = true;
    };
  }, [agentApi]);
  return templates;
}

// Agent mode (spec §4): the model selector's second tab lists the usable agent templates, a
// draft pick binds an empty chat to one, and the agent view reports back when its session
// starts or fails to.
export function useAgentMode(c: ChatStore) {
  const { agentApi, agentTemplateId, markAgentChat, renameChat, chats, activeChatId } = c;
  const agentTemplates = useUsableAgentTemplates(agentApi);
  const [agentDraft, setAgentDraft] = useState<{ chatId: string | null; templateId: string }>({
    chatId: null,
    templateId: '',
  });
  const [agentsTab, setAgentsTab] = useState(false);
  const loadVaultEntries = useCallback(
    () => agentApi?.myVaultEntries() ?? Promise.resolve([]),
    [agentApi],
  );
  const { fetchAgentModels: fetchAgentModelsProp } = c;
  const fetchAgentModels = useCallback(
    (tokenId: string) => fetchAgentModelsProp?.(tokenId) ?? Promise.resolve([]),
    [fetchAgentModelsProp],
  );
  const mode = agentModeOf({
    agentApiPresent: agentApi !== null,
    agentTemplateId,
    agentsTab,
    agentDraft,
    activeChatId,
    messageCount: c.messages.length,
    templates: agentTemplates,
  });
  const onAgentStarting = useCallback(
    async (chatId: string, templateId: string, firstPrompt: string) => {
      markAgentChat(chatId, templateId);
      // An untitled chat is named after its first message (a rename is refused once the
      // session prompts, so it goes first).
      if (!(chats.find((ch) => ch.id === chatId)?.title ?? '').trim()) {
        await renameChat(chatId, firstPrompt.replace(/\s+/g, ' ').slice(0, 60));
      }
    },
    [markAgentChat, renameChat, chats],
  );
  const onAgentStartFailed = useCallback(
    (chatId: string) => markAgentChat(chatId, ''),
    [markAgentChat],
  );
  const selectDraftTemplate = (id: string) =>
    setAgentDraft({ chatId: activeChatId, templateId: id });
  return {
    ...mode,
    agentApi,
    agentTemplates,
    agentsTab,
    setAgentsTab,
    selectDraftTemplate,
    loadVaultEntries,
    fetchAgentModels,
    onAgentStarting,
    onAgentStartFailed,
  };
}
