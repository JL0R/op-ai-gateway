// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box } from '@mui/material';
import { SearchableSelect } from '../shared/SearchableSelect';
import type { Translation } from '../shared/types';
import type { ChatStore } from './ChatStore';
import { modelHelperTextOf, modelPickerOptionsOf, threadKindFlags } from './chatDerivations';
import type { useChatSuggestions } from './suggest/useChatSuggestions';

// The run-as token picker, the model picker and (on a text thread) the suggestion model picker.
export function ChatPickers({
  t,
  c,
  suggestions,
}: Readonly<{
  t: Translation;
  c: ChatStore;
  suggestions: ReturnType<typeof useChatSuggestions>;
}>) {
  const { isTextThread } = threadKindFlags(c.chatKind);
  const modelPickerOptions = modelPickerOptionsOf(c, t);
  const modelHelperText = modelHelperTextOf(c, t);
  // Run-as token + model pickers are ALWAYS stacked (single column) so the layout does not
  // reflow when the sidebar panel is opened/closed.
  return (
    <Box sx={{ display: 'grid', gridTemplateColumns: 'minmax(0, 460px)', gap: 2.25 }}>
      <SearchableSelect
        id="chat-run-as-token"
        label={t.chatRunAsTokenLabel}
        value={c.selectedTokenId}
        onChange={(value) => c.setSelectedTokenId(value)}
        disabled={c.streaming}
        options={[
          { value: '', label: t.chatRunAsNone },
          ...c.usableTokens.map((tk) => ({ value: tk.id, label: tk.name })),
        ]}
      />
      <SearchableSelect
        id="chat-model"
        label={t.chatModel}
        value={c.model}
        onChange={(value) => c.setModel(value)}
        disabled={c.streaming || c.overrideLocksModel}
        helperText={modelHelperText}
        // A loaded option renders a green dot BOTH in the dropdown and (once
        // selected) before the name in the field. A picked-but-unavailable model
        // shows a red "!" in the same leading spot instead (not for an empty,
        // deliberately cleared selection) — see SearchableSelect.
        // Not while the token's scoped list is still loading: the picked model
        // is unknown, not unavailable (the send guard stays on modelAvailable).
        unavailable={
          (c.model !== '' || c.overrideModel !== '') && !c.modelAvailable && !c.modelsLoading
        }
        unavailableTitle={t.chatModelUnavailable}
        options={modelPickerOptions}
      />
      {isTextThread && (
        <SearchableSelect
          id="chat-suggest-model"
          label={t.chatSuggestModel}
          {...suggestions.picker}
        />
      )}
    </Box>
  );
}
