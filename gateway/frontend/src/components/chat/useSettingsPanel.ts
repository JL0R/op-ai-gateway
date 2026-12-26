// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { parseAudioPassthrough, parseTranscriptionPassthrough, type ChatStore } from './ChatStore';
import { threadKindFlags } from './chatDerivations';

// The open/closed state of the settings panel and its collapsible "Advanced" sections, and
// the passthrough validity that holds the speech and transcription ones open.
export interface SettingsPanelState {
  settingsOpen: boolean;
  toggleSettings: () => void;
  imageAdvanced: { open: boolean; toggle: () => void };
  speech: {
    advancedOpen: boolean;
    toggleAdvanced: () => void;
    passthroughInvalid: boolean;
    passthroughParse: ReturnType<typeof parseAudioPassthrough>;
  };
  transcription: {
    advancedOpen: boolean;
    toggleAdvanced: () => void;
    passthroughInvalid: boolean;
    passthroughParse: ReturnType<typeof parseTranscriptionPassthrough>;
  };
}

export function useSettingsPanel(c: ChatStore): SettingsPanelState {
  const [showSettings, setShowSettings] = useState(false);
  // The advanced (sd-server) image knobs are collapsed by default: they are
  // power-user controls below the common size/count/format settings.
  const [showAdvanced, setShowAdvanced] = useState(false);
  // The speech thread's own collapsible "Advanced" (the JSON passthrough). Separate
  // from the image one: the two never show together, and a speech thread should not
  // open expanded because an image thread's section was left open.
  const [showSpeechAdvanced, setShowSpeechAdvanced] = useState(false);
  // And the transcription thread's: its own, for the same reason (a transcription thread should
  // not open expanded because a speech thread's section was left open).
  const [showTranscriptionAdvanced, setShowTranscriptionAdvanced] = useState(false);
  const { isSpeechThread, isTranscriptionThread } = threadKindFlags(c.chatKind);

  // The advanced passthrough is the one speech or transcription setting the store REFUSES a send
  // (and a regenerate) for when it is not a JSON object or names a field the run owns
  // (chatAudioPassthroughInvalid, chatSpeechPassthroughReserved and their transcription twins --
  // the transcription one also refuses a field name a form cannot carry), and the
  // field is inside two things the user can close: the settings panel and the Advanced
  // section. A refusal that names a field the user cannot see is useless, so while the
  // text is invalid (the same parse the store refuses on) both stay open: the toast and
  // the field's own error then always point at something on screen. Typing alone cannot
  // hide it, but a remount can -- the store (and so the text) outlives this view, whose
  // own open/closed state starts collapsed again -- hence the derivation here rather
  // than only the toggles' guard below. Once the text is fixed or blank, neither is held open.
  const passthroughParse = parseAudioPassthrough(c.audioSettings.passthrough);
  const passthroughInvalid = isSpeechThread && passthroughParse.status === 'invalid';
  const transcriptionPassthroughParse = parseTranscriptionPassthrough(
    c.transcriptionSettings.passthrough,
  );
  const transcriptionPassthroughInvalid =
    isTranscriptionThread && transcriptionPassthroughParse.status === 'invalid';
  // The toggles' updater: a click while the text is invalid keeps the thing OPEN
  // (rather than flipping state the user cannot see), so fixing the text -- whose last
  // keystroke makes it valid -- does not collapse the field out from under the cursor.
  // The two kinds' flags can never both be set (each needs its own kind of thread), so one
  // updater serves the settings panel's toggle and both Advanced toggles.
  const toggleOpen = (open: boolean) =>
    passthroughInvalid || transcriptionPassthroughInvalid || !open;
  return {
    settingsOpen: showSettings || passthroughInvalid || transcriptionPassthroughInvalid,
    toggleSettings: () => setShowSettings(toggleOpen),
    // The image Advanced toggle is a plain flip: no passthrough lives in it.
    imageAdvanced: { open: showAdvanced, toggle: () => setShowAdvanced((open) => !open) },
    speech: {
      advancedOpen: showSpeechAdvanced || passthroughInvalid,
      toggleAdvanced: () => setShowSpeechAdvanced(toggleOpen),
      passthroughInvalid,
      passthroughParse,
    },
    transcription: {
      advancedOpen: showTranscriptionAdvanced || transcriptionPassthroughInvalid,
      toggleAdvanced: () => setShowTranscriptionAdvanced(toggleOpen),
      passthroughInvalid: transcriptionPassthroughInvalid,
      passthroughParse: transcriptionPassthroughParse,
    },
  };
}
