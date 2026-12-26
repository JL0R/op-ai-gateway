// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box } from '@mui/material';
import type { Translation } from '../shared/types';
import { ChatImageAdvancedSettings } from './ChatImageAdvancedSettings';
import { ChatImageSettings } from './ChatImageSettings';
import { ChatServerOverrideSettings } from './ChatServerOverrideSettings';
import { ChatSpeechSettings } from './ChatSpeechSettings';
import type { ChatStore } from './ChatStore';
import { ChatTextSettings } from './ChatTextSettings';
import { ChatTranscriptionSettings } from './ChatTranscriptionSettings';
import { reasoningOptionsOf, threadKindFlags } from './chatDerivations';
import type { SettingsPanelState } from './useSettingsPanel';

// The settings panel: the knobs of the thread's kind, then the server override.
export function ChatSettingsPanel({
  t,
  c,
  settings,
}: Readonly<{ t: Translation; c: ChatStore; settings: SettingsPanelState }>) {
  const { isImageThread, isSpeechThread, isTranscriptionThread, isTextThread } = threadKindFlags(
    c.chatKind,
  );
  const reasoningOptions = reasoningOptionsOf(c.effectiveReasoning, t);
  return (
    <Box
      sx={{
        display: 'grid',
        gap: 1.75,
        mb: 2,
        p: 2,
        border: '1px solid var(--line)',
        bgcolor: 'var(--page)',
      }}
    >
      {isTextThread && <ChatTextSettings t={t} c={c} reasoningOptions={reasoningOptions} />}
      {isImageThread && <ChatImageSettings t={t} c={c} />}
      {isImageThread && (
        <ChatImageAdvancedSettings
          t={t}
          c={c}
          advancedOpen={settings.imageAdvanced.open}
          onToggleAdvanced={settings.imageAdvanced.toggle}
        />
      )}
      {isSpeechThread && (
        <ChatSpeechSettings
          t={t}
          c={c}
          advancedOpen={settings.speech.advancedOpen}
          onToggleAdvanced={settings.speech.toggleAdvanced}
          passthroughInvalid={settings.speech.passthroughInvalid}
          passthroughParse={settings.speech.passthroughParse}
        />
      )}
      {isTranscriptionThread && (
        <ChatTranscriptionSettings
          t={t}
          c={c}
          advancedOpen={settings.transcription.advancedOpen}
          onToggleAdvanced={settings.transcription.toggleAdvanced}
          passthroughInvalid={settings.transcription.passthroughInvalid}
          passthroughParse={settings.transcription.passthroughParse}
        />
      )}
      {(c.manageableServers.length > 0 || c.serverOverrideLocksChat) && (
        <ChatServerOverrideSettings t={t} c={c} />
      )}
    </Box>
  );
}
