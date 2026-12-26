// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { RefObject } from 'react';
import { Box } from '@mui/material';
import type { FilePanelApi } from '../files/FilePanel';
import type { Translation } from '../shared/types';
import { VoiceChatControl } from '../VoiceChatControl';
import { ChatComposer } from './ChatComposer';
import { ChatPickers } from './ChatPickers';
import { ChatSettingsPanel } from './ChatSettingsPanel';
import type { ChatStore } from './ChatStore';
import { ChatToolbar } from './ChatToolbar';
import { ChatTranscriptRows } from './ChatTranscriptRows';
import type { useChatSuggestions } from './suggest/useChatSuggestions';
import type { SettingsPanelState } from './useSettingsPanel';

// The chat thread proper (everything but agent mode): pickers, toolbar, the settings panel
// while open, the transcript, the voice control and the composer.
export function ChatPane({
  t,
  c,
  settings,
  suggestions,
  promptRef,
  voiceChatOn,
  filesApi,
  filesPanelOpen,
  onToggleFilesPanel,
}: Readonly<{
  t: Translation;
  c: ChatStore;
  settings: SettingsPanelState;
  suggestions: ReturnType<typeof useChatSuggestions>;
  promptRef: RefObject<HTMLTextAreaElement | null>;
  voiceChatOn: boolean;
  filesApi?: FilePanelApi;
  filesPanelOpen: boolean;
  onToggleFilesPanel: () => void;
}>) {
  // Voice Chat is offered on a text thread of a gateway that has any transcription or speech
  // model. A conversation that is on keeps its control on screen whatever the catalogue does
  // meanwhile -- it is the way to end it -- and so does a failure, until it has been read.
  const showVoiceChat = c.voiceChatOffered || voiceChatOn || c.voiceChat.error !== null;
  return (
    <>
      <ChatPickers t={t} c={c} suggestions={suggestions} />

      <ChatToolbar
        t={t}
        c={c}
        filesApi={filesApi}
        filesPanelOpen={filesPanelOpen}
        onToggleFilesPanel={onToggleFilesPanel}
        onToggleSettings={settings.toggleSettings}
      />

      {settings.settingsOpen && <ChatSettingsPanel t={t} c={c} settings={settings} />}

      <Box
        sx={{
          minHeight: 260,
          my: 3,
          border: '1px solid var(--line)',
          bgcolor: 'var(--page)',
          p: 2.25,
        }}
        role="log"
        aria-label={t.chatStreamLabel}
        aria-live="polite"
        aria-relevant="additions text"
      >
        <ChatTranscriptRows t={t} c={c} />
      </Box>

      {showVoiceChat && c.activeChatCanWrite && (
        <VoiceChatControl
          t={t}
          voice={c.voiceChat}
          capable={c.voiceChatCapable}
          gap={c.voiceChatGap}
          busy={c.streaming}
          models={c.voiceChatModels}
        />
      )}

      <ChatComposer
        t={t}
        c={c}
        suggestions={suggestions}
        promptRef={promptRef}
        voiceChatOn={voiceChatOn}
      />
    </>
  );
}
