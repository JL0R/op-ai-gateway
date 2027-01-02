// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useState } from 'react';
import { Alert, Box, Button, Stack, TextField, Typography } from '@mui/material';
import type { AgentTemplateRef, ModelOption, PortalToken, VaultEntryRef } from '../../api';
import type { Translation } from '../shared/types';
import { agentEndReasonLabel } from '../AgentSessionsTable';
import { AgentStartPanel } from './AgentStartPanel';
import { AgentStatusBar } from './AgentStatusBar';
import { AgentTranscript } from './AgentBlocks';
import { useAgentSync } from './useAgentSync';
import {
  agentSessionEnded,
  useAgentChat,
  type AgentChatApi,
  type AgentChatNotice,
  type AgentStartParams,
} from './useAgentChat';

// The agent mode of the portal chat: the start panel of a draft, then the live session of the
// chat (status bar, transcript with its blocks and requests, composer, the banner of an ended
// session). Everything about the session comes from the chat's own event stream.
export function AgentChatView({
  t,
  api,
  chatId,
  template,
  tokens,
  loadVaultEntries,
  fetchModels,
  onStarting,
  onStartFailed,
  onError,
  onNotice,
}: Readonly<{
  t: Translation;
  api: AgentChatApi;
  chatId: string | null;
  // The template of a draft (the picker's choice); unused once the chat is bound.
  template: AgentTemplateRef | null;
  tokens: PortalToken[];
  loadVaultEntries: () => Promise<VaultEntryRef[]>;
  fetchModels: (tokenId: string) => Promise<ModelOption[]>;
  // Called before a session start's request: the chat is an agent chat from here on, whose
  // document the server owns.
  onStarting: (chatId: string, templateId: string, firstPrompt: string) => void | Promise<void>;
  // The start request failed: the chat is no agent chat after all.
  onStartFailed: (chatId: string) => void;
  onError: (err: unknown) => void;
  onNotice: (message: string) => void;
}>) {
  const notice = useCallback(
    (kind: AgentChatNotice) => {
      if (kind === 'answered_elsewhere') onNotice(t.agentPermissionAnsweredElsewhere);
      if (kind === 'turn_not_cancelable') onNotice(t.agentTurnNotCancelable);
    },
    [onNotice, t],
  );
  const chat = useAgentChat(api, chatId, onError, notice);
  const [text, setText] = useState('');
  const [newSession, setNewSession] = useState(false);
  const [starting, setStarting] = useState(false);
  const bound = chat.settings.sessionId !== '';
  const ended = agentSessionEnded(chat.session.state);
  const sync = useAgentSync(api, chatId, bound && chat.session.state !== '' && !ended);

  if (!chatId || !chat.loaded) return null;

  const start = async (prompt: string, params: AgentStartParams) => {
    setStarting(true);
    try {
      await onStarting(chatId, params.templateId, prompt);
      if (!(await chat.send(prompt, params))) onStartFailed(chatId);
    } finally {
      setStarting(false);
    }
  };

  if (!bound && chat.messages.length === 0) {
    if (!template) return null;
    return (
      <AgentStartPanel
        t={t}
        template={template}
        tokens={tokens}
        loadVaultEntries={loadVaultEntries}
        fetchModels={fetchModels}
        busy={starting}
        onStart={(prompt, params) => void start(prompt, params)}
      />
    );
  }

  const composerOpen = !ended || newSession;
  const submit = async () => {
    const value = text.trim();
    if (value === '') return;
    const ok = await chat.send(value, undefined, ended);
    if (ok) {
      setText('');
      setNewSession(false);
    }
  };

  return (
    <Box>
      <AgentStatusBar
        t={t}
        session={chat.session}
        info={chat.info}
        repo={chat.settings.repo}
        turnActive={chat.turnActive}
        turnAnchor={chat.turnAnchor}
        sync={sync}
        onStop={() => void chat.stop()}
        onCancelTurn={() => void chat.cancelTurn()}
        onConfig={(id, value) => void chat.setConfig(id, value)}
      />
      {chat.streamLost && (
        <Alert
          severity="warning"
          sx={{ mb: 1.5 }}
          action={
            <Button color="inherit" size="small" onClick={chat.retryStream}>
              {t.agentStreamRetry}
            </Button>
          }
        >
          {t.agentStreamLost}
        </Alert>
      )}
      <Box
        role="log"
        aria-label={t.chatStreamLabel}
        aria-live="polite"
        sx={{ minHeight: 200, my: 2 }}
      >
        {chat.messages.length === 0 && (
          <Typography sx={{ color: 'var(--muted)', fontWeight: 700 }}>
            {t.agentEmptyChat}
          </Typography>
        )}
        <AgentTranscript
          t={t}
          messages={chat.messages}
          pending={chat.pending}
          onPermission={(id, option) => chat.answerPermission(id, option)}
          onElicitation={(id, response) => void chat.answerElicitation(id, response)}
        />
      </Box>
      {ended && (
        <Alert
          severity={chat.session.state === 'failed' ? 'error' : 'info'}
          data-testid="agent-ended-banner"
          sx={{ mb: 1.5 }}
          action={
            !newSession && (
              <Button color="inherit" size="small" onClick={() => setNewSession(true)}>
                {t.agentNewSession}
              </Button>
            )
          }
        >
          {t.agentEndedBanner}
          {chat.session.endReason && `: ${agentEndReasonLabel(t, chat.session.endReason)}`}
          {chat.session.detail && ` (${chat.session.detail})`}
          {`. ${t.agentEndedResumeHint}`}
        </Alert>
      )}
      {composerOpen && (
        <Stack direction="row" sx={{ gap: 1, alignItems: 'flex-end' }}>
          <TextField
            fullWidth
            multiline
            minRows={2}
            size="small"
            label={t.agentComposerLabel}
            value={text}
            disabled={chat.turnActive}
            onChange={(e) => setText(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) {
                e.preventDefault();
                void submit();
              }
            }}
          />
          <Button
            variant="contained"
            disabled={chat.turnActive || text.trim() === ''}
            onClick={() => void submit()}
          >
            {t.agentSend}
          </Button>
        </Stack>
      )}
    </Box>
  );
}
