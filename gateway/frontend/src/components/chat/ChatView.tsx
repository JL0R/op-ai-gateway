// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useMemo, useRef } from 'react';
import { Box, Paper } from '@mui/material';
import type { Translation } from '../shared/types';
import { PageTitle } from '../shared/PageTitle';
import { useChatStore } from './ChatStore';
import { ChatSidebar } from './ChatSidebar';
import { ChatPane } from './ChatPane';
import { threadKindFlags } from './chatDerivations';
import { usePersistedFlag } from './usePersistedFlag';
import { useAgentMode } from './useAgentMode';
import { useSettingsPanel } from './useSettingsPanel';
import { FilePanel, type FilePanelApi } from '../files/FilePanel';
import { AgentChatView } from './AgentChatView';
import { AgentPicker } from './AgentPicker';
import { useChatSuggestions } from './suggest/useChatSuggestions';
import { formatPortalError } from '../shared/format';
import { useToast } from '../shared/ToastProvider';

const SIDEBAR_COLLAPSED_KEY = 'op.chat.sidebarCollapsed';
const FILES_PANEL_OPEN_KEY = 'op.chat.filesPanelOpen';

// The chat transcript, settings, and stream driver live in ChatStoreProvider
// (mounted above the view switch in App) so a stream keeps running when the
// user navigates away and back. This view is a thin presentation layer over
// useChatStore(): it wires the agent-mode, settings-panel and suggestion hooks and the
// persisted sidebar and files-panel flags, and hands the thread itself to ChatPane.
export function ChatView({
  t,
  filesApi,
}: Readonly<{
  t: Translation;
  // The file panel's api; given only while the files module is on, which is what
  // shows the panel and its toggle.
  filesApi?: FilePanelApi;
}>) {
  const c = useChatStore();
  const { activeChatId } = c;
  const { showError, showInfo } = useToast();
  const agent = useAgentMode(c);
  const settings = useSettingsPanel(c);
  const [sidebarCollapsed, toggleSidebar] = usePersistedFlag(SIDEBAR_COLLAPSED_KEY);
  const [filesPanelOpen, toggleFilesPanel] = usePersistedFlag(FILES_PANEL_OPEN_KEY);

  // A refine (the per-image action on a generated result) seeds the composer with that
  // image as the source of the next edit; the user's next move is to say what to
  // change, and the composer may be far below the image they clicked, so the prompt
  // field takes the focus (which also scrolls it into view). The store only bumps a
  // counter; the view acts on a CHANGE of it, so a remount of this view (the store
  // lives above the view switch) does not replay an old refine.
  const promptRef = useRef<HTMLTextAreaElement | null>(null);
  const handledFocusRequest = useRef(c.composerFocusRequest);
  useEffect(() => {
    if (handledFocusRequest.current === c.composerFocusRequest) return;
    handledFocusRequest.current = c.composerFocusRequest;
    promptRef.current?.focus();
  }, [c.composerFocusRequest]);

  const { isTextThread } = threadKindFlags(c.chatKind);

  // Every tool result may have changed the files (the file tools, a container
  // server writing to a mounted area): the file panel polls when this count moves.
  const toolResults = useMemo(
    () => c.messages.reduce((n, m) => (m.role === 'tool' ? n + 1 : n), 0),
    [c.messages],
  );

  // Voice Chat: a spoken conversation with the thread's model (see ChatPane). While one is
  // on, the text composer's Send is closed: the gateway commits the thread's turns itself then.
  const voiceChatOn = c.voiceChat.state !== 'off';

  // Prompt suggestions (ghost text) for the composer: the picker under the model and the
  // overlay's props (see useChatSuggestions).
  const suggestions = useChatSuggestions({
    t,
    modelOptions: c.modelOptions,
    modelsLoading: c.modelsLoading,
    messages: c.messages,
    chatSuggest: c.chatSuggest,
    runAsTokenId: c.selectedTokenId,
    chatId: activeChatId,
    active: isTextThread && !agent.agentMode && !c.streaming && !voiceChatOn,
    promptRef,
    refreshModels: c.refreshModelListing,
  });

  return (
    <>
      <PageTitle title={t.chat} subtitle={t.chatIntro} titleId="chat-heading" />
      <Box sx={{ display: 'flex', gap: 2, alignItems: 'stretch', minHeight: 0 }}>
        <ChatSidebar t={t} collapsed={sidebarCollapsed} onToggleCollapse={toggleSidebar} />
        <Paper
          component="section"
          variant="outlined"
          sx={{ p: 3, flex: 1, minWidth: 0 }}
          aria-labelledby="chat-heading"
        >
          {agent.showAgentPicker && (
            <AgentPicker
              t={t}
              templates={agent.agentTemplates}
              agentsTab={agent.agentsTab}
              onTab={agent.setAgentsTab}
              templateId={agent.draftTemplateId}
              onTemplate={agent.selectDraftTemplate}
            />
          )}
          {agent.agentMode && agent.agentApi && (
            <AgentChatView
              key={activeChatId}
              t={t}
              api={agent.agentApi}
              chatId={activeChatId}
              template={agent.agentTemplate}
              tokens={c.usableTokens}
              loadVaultEntries={agent.loadVaultEntries}
              fetchModels={agent.fetchAgentModels}
              onStarting={agent.onAgentStarting}
              onStartFailed={agent.onAgentStartFailed}
              onError={(err) => showError(formatPortalError(err, t))}
              onNotice={(message) => showInfo(message)}
            />
          )}
          {!agent.agentMode && (
            <ChatPane
              t={t}
              c={c}
              settings={settings}
              suggestions={suggestions}
              promptRef={promptRef}
              voiceChatOn={voiceChatOn}
              filesApi={filesApi}
              filesPanelOpen={filesPanelOpen}
              onToggleFilesPanel={toggleFilesPanel}
            />
          )}
        </Paper>

        {filesApi && filesPanelOpen && !agent.agentMode && (
          <Box
            sx={{
              flexShrink: 0,
              width: 360,
              // Below 900px the panel does not fit beside the chat: it floats over it.
              position: { xs: 'fixed', md: 'static' },
              top: { xs: 72, md: 'auto' },
              right: { xs: 0, md: 'auto' },
              bottom: { xs: 0, md: 'auto' },
              maxWidth: { xs: '100vw', md: 360 },
              overflow: 'auto',
              zIndex: { xs: 1200, md: 'auto' },
            }}
          >
            <FilePanel
              t={t}
              api={filesApi}
              chatId={activeChatId}
              attachEnabled={isTextThread}
              visionCapable={c.attachMode === 'vision'}
              onAttachText={(text) => c.setInput((prev) => (prev ? `${text}\n\n${prev}` : text))}
              onAttachImage={(file) => void c.attachImageFile(file)}
              changeSignal={toolResults}
            />
          </Box>
        )}
      </Box>
    </>
  );
}
