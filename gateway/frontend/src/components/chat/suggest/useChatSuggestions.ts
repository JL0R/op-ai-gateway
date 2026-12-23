// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useMemo, useRef, useState, type RefObject } from 'react';
import type { ModelOption, PortalApi } from '../../../api';
import { formatPortalError } from '../../shared/format';
import type { SearchableOption } from '../../shared/SearchableSelect';
import type { Translation } from '../../shared/types';
import type { ChatUiMessage } from '../chatDoc';
import { useGhostSuggestion } from './useGhostSuggestion';
import {
  isSuggestEligible,
  readSuggestModel,
  suggestHistory,
  writeSuggestModel,
} from './suggestModels';

export type ChatSuggestionsOptions = {
  t: Translation;
  // The current model listing (the run-as token's own while one is selected).
  modelOptions: ModelOption[];
  modelsLoading: boolean;
  messages: ChatUiMessage[];
  chatSuggest: PortalApi['chatSuggest'] | null;
  runAsTokenId: string;
  chatId: string | null;
  // The thread can take suggestions right now: a text thread, no agent mode, nothing
  // streaming, voice chat off. Dropping it resets the hook (its not_ready/error latch).
  active: boolean;
  // The composer's textarea: its live value is read when the caret or focus changes.
  promptRef: RefObject<HTMLTextAreaElement | null>;
};

// The loaded dot's tooltip of a model option: where it is loaded, when the listing says.
export function loadedTitleOf(option: ModelOption, t: Translation): string {
  return option.loaded_on && option.loaded_on.length > 0
    ? `${t.chatModelLoadedOn}: ${option.loaded_on.join(', ')}`
    : t.chatModelLoaded;
}

// The suggest call of a store without the suggestion endpoint: never asked (suggestions
// are off then), only there so the hook always has a function.
const noSuggest = () => Promise.resolve('');

// The chat composer's prompt suggestions (ghost text): the per-browser choice of a local
// chat or FIM model, the picker's options and hint, and the props that drive the composer's
// GhostTextField. A stored model the current listing (another run-as token, a model gone)
// does not offer reads as Off, but the stored choice is kept, so it comes back with the
// listing that has it.
export function useChatSuggestions(o: ChatSuggestionsOptions) {
  const { t, promptRef } = o;
  const [modelId, setModelId] = useState<string>(readSuggestModel);
  const models = useMemo(() => o.modelOptions.filter(isSuggestEligible), [o.modelOptions]);
  const model = models.find((option) => option.id === modelId);
  // Not while the token's own listing is still loading: the model is unknown, not gone.
  const gone = modelId !== '' && !model && !o.modelsLoading;
  // Only completed turns are context: a pending (still streaming) answer is left out.
  // Memoised on the transcript so the hook sees the same history until the messages change.
  const history = useMemo(
    () => suggestHistory(o.messages.filter((m) => m.status !== 'pending')),
    [o.messages],
  );
  const ghost = useGhostSuggestion({
    enabled: o.chatSuggest !== null && model?.loaded === true && o.active,
    model: model?.id ?? '',
    // The run-as token only: the thread's server override is deliberately not sent.
    runAsTokenId: o.runAsTokenId,
    // A different chat, token or model never shows (or reuses) the old suggestion.
    contextKey: `${o.chatId ?? ''}|${o.runAsTokenId}|${model?.id ?? ''}`,
    history,
    suggest: o.chatSuggest ?? noSuggest,
  });

  // Focus is a property of the draft, not of `enabled`: leaving the composer (to the picker
  // its hint points to, say) must not reset the not_ready/error hint, so an unfocused draft
  // is merely reported as ineligible (no request, the pause and any answer in flight dropped).
  const focusedRef = useRef(false);
  const { onDraftChange } = ghost;
  const report = useCallback(
    (caret: number, hasSelection: boolean, composing: boolean) => {
      // The textarea's live value: a caret report runs right after onChange, before React
      // re-rendered with the new draft.
      const text = promptRef.current?.value ?? '';
      // Suggestions only at the END of the draft (nothing but whitespace after the caret):
      // mid-draft the ghost text would be drawn over the text after the caret, which a
      // textarea cannot reflow around. Such a draft is ineligible, the same as a selection.
      const atDraftEnd = text.slice(caret).trim() === '';
      onDraftChange(text, caret, hasSelection || !atDraftEnd || !focusedRef.current, composing);
    },
    [onDraftChange, promptRef],
  );
  const reportCurrent = useCallback(() => {
    const el = promptRef.current;
    if (el) report(el.selectionStart, el.selectionStart !== el.selectionEnd, false);
  }, [promptRef, report]);

  const options: SearchableOption[] = [
    { value: '', label: t.chatSuggestOff },
    ...models.map((option) => ({
      value: option.id,
      label: option.fim ? `${option.display_name} (${t.chatSuggestFimMark})` : option.display_name,
      loaded: option.loaded,
      loadedTitle: loadedTitleOf(option, t),
    })),
  ];
  let helperText: string | undefined;
  if (gone) helperText = t.chatSuggestModelGone;
  else if (model && (model.loaded !== true || ghost.status === 'not_ready')) {
    helperText = t.chatSuggestNotLoaded;
  } else if (ghost.status === 'error' && ghost.error !== undefined) {
    // A failure (a 401/403 included: the backend may relay an upstream credential error)
    // is a suggestion failure only, shown here at most once a minute per message (the
    // hook's throttle) and localised like every portal error -- never the session expiry.
    helperText = t.chatSuggestError(formatPortalError(ghost.error, t));
  }

  return {
    picker: {
      value: model ? model.id : '',
      onChange: (value: string) => {
        setModelId(value);
        writeSuggestModel(value);
      },
      options,
      helperText,
    },
    field: {
      suggestion: ghost.suggestion,
      // Runs before the parent's setInput has re-rendered: it must not read the draft for
      // the accepted text, only drop the suggestion.
      onAccept: () => {
        ghost.accept();
      },
      onDismiss: ghost.dismiss,
      onCaretChange: report,
      // A refocused draft with the caret at its end is asked for once after the pause.
      onFocus: () => {
        focusedRef.current = true;
        reportCurrent();
      },
      onBlur: () => {
        focusedRef.current = false;
        reportCurrent();
      },
    },
    // A draft change the composer does not report (the send clearing it) drops the suggestion.
    dismiss: ghost.dismiss,
  };
}
