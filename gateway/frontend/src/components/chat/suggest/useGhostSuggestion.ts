// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useRef, useState } from 'react';
import { PortalApiError, type ChatSuggestArgs, type ChatSuggestTurn } from '../../../api';

const DEFAULT_DEBOUNCE_MS = 300;
const ERROR_THROTTLE_MS = 60_000;
const NOT_READY_CODE = 'portal.chat_suggest_not_ready';

export type GhostState = {
  suggestion: string;
  status: 'idle' | 'not_ready' | 'error';
  errorMessage?: string;
  // The reported failure itself (set together with errorMessage), so the caller can
  // localise it (formatPortalError) instead of showing the backend's raw message.
  error?: unknown;
};

export type GhostOptions = {
  enabled: boolean;
  model: string;
  runAsTokenId: string;
  // chat id + token id + model: an answer or cache entry from another context
  // is never shown.
  contextKey: string;
  history: ChatSuggestTurn[];
  suggest: (args: ChatSuggestArgs, signal: AbortSignal) => Promise<string>;
  // Changes whenever a refreshed model listing arrives (any value, compared by identity).
  // A change while enabled clears the not_ready latch and asks once more for an eligible
  // draft: the 409 may have meant "every instance busy" or "not loaded yet", and the
  // refreshed listing still reports the model loaded.
  listingKey?: unknown;
  debounceMs?: number;
  now?: () => number;
};

// hasSelection and composing are kept as the caller reported them, so the draft can be
// judged again when the hook becomes enabled (recover).
type Draft = {
  text: string;
  caret: number;
  eligible: boolean;
  hasSelection: boolean;
  composing: boolean;
};
type CacheEntry = { contextKey: string; prefix: string; completion: string };

// Mirrors CompletionEngine.fromCache in the VS Code extension: the typed text
// must be a strict prefix of the remaining completion.
function fromCache(c: CacheEntry | undefined, contextKey: string, prefix: string) {
  if (c?.contextKey !== contextKey || !prefix.startsWith(c.prefix)) return undefined;
  const typed = prefix.slice(c.prefix.length);
  if (typed === '' || typed.length >= c.completion.length || !c.completion.startsWith(typed)) {
    return undefined;
  }
  return c.completion.slice(typed.length);
}

// Whether this error message may be shown now: a message repeated within the throttle
// window stays quiet. Reporting records it and forgets the messages whose window passed.
function claimErrorReport(reported: Map<string, number>, message: string, now: number): boolean {
  const last = reported.get(message);
  if (last !== undefined && now - last < ERROR_THROTTLE_MS) return false;
  for (const [m, at] of reported) {
    if (now - at >= ERROR_THROTTLE_MS) reported.delete(m);
  }
  reported.set(message, now);
  return true;
}

export function useGhostSuggestion(opts: GhostOptions) {
  const [state, setState] = useState<GhostState>({ suggestion: '', status: 'idle' });
  const optsRef = useRef(opts);
  optsRef.current = opts;

  const draftRef = useRef<Draft>({
    text: '',
    caret: 0,
    eligible: false,
    hasSelection: false,
    composing: false,
  });
  const cacheRef = useRef<CacheEntry | undefined>(undefined);
  const suggestionRef = useRef('');
  const timerRef = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const ctrlRef = useRef<AbortController | undefined>(undefined);
  const inFlightRef = useRef(false);
  const pendingRef = useRef(false); // the pause passed while a request was in flight
  const notReadyRef = useRef(false);
  const epochRef = useRef(0); // bumped when enabled drops or the context changes
  const mountedRef = useRef(true);
  const lastReportedRef = useRef(new Map<string, number>());

  const setSuggestion = useCallback((suggestion: string) => {
    suggestionRef.current = suggestion;
    setState((s) => (s.suggestion === suggestion ? s : { ...s, suggestion }));
  }, []);

  const clearTimer = useCallback(() => {
    if (timerRef.current !== undefined) clearTimeout(timerRef.current);
    timerRef.current = undefined;
  }, []);

  const fireRef = useRef<() => void>(() => undefined);
  fireRef.current = () => {
    pendingRef.current = false;
    const o = optsRef.current;
    const d = draftRef.current;
    if (!o.enabled || !d.eligible || notReadyRef.current) return;
    if (inFlightRef.current) {
      pendingRef.current = true;
      return;
    }
    const epoch = epochRef.current;
    const asked = {
      contextKey: o.contextKey,
      prefix: d.text.slice(0, d.caret),
      suffix: d.text.slice(d.caret),
    };
    const ctrl = new AbortController();
    ctrlRef.current = ctrl;
    inFlightRef.current = true;
    const settled = () => {
      inFlightRef.current = false;
      if (ctrlRef.current === ctrl) ctrlRef.current = undefined;
      if (!mountedRef.current) return;
      if (pendingRef.current) fireRef.current();
    };
    const fresh = () => {
      const cur = draftRef.current;
      return (
        mountedRef.current &&
        optsRef.current.enabled &&
        optsRef.current.contextKey === asked.contextKey &&
        cur.eligible &&
        cur.text.slice(0, cur.caret) === asked.prefix &&
        cur.text.slice(cur.caret) === asked.suffix
      );
    };
    optsRef.current
      .suggest(
        {
          model: o.model,
          prefix: asked.prefix,
          suffix: asked.suffix,
          history: o.history,
          runAsTokenId: o.runAsTokenId || undefined,
        },
        ctrl.signal,
      )
      .then(
        (completion) => {
          if (fresh() && completion !== '') {
            cacheRef.current = {
              contextKey: asked.contextKey,
              prefix: asked.prefix,
              completion,
            };
            setSuggestion(completion);
          }
          if (mountedRef.current)
            setState((s) => ({ ...s, status: 'idle', errorMessage: undefined, error: undefined }));
          settled();
        },
        (err: unknown) => {
          const current = epochRef.current === epoch;
          if (mountedRef.current && !ctrl.signal.aborted && current) {
            if (err instanceof PortalApiError && err.code === NOT_READY_CODE) {
              notReadyRef.current = true;
              pendingRef.current = false;
              setState({ suggestion: suggestionRef.current, status: 'not_ready' });
            } else {
              const message = err instanceof Error ? err.message : 'Suggestion failed';
              const report = claimErrorReport(
                lastReportedRef.current,
                message,
                (optsRef.current.now ?? Date.now)(),
              );
              setState((s) => ({
                ...s,
                status: 'error',
                errorMessage: report ? message : undefined,
                error: report ? err : undefined,
              }));
            }
          }
          settled();
        },
      );
  };

  const onDraftChange = useCallback(
    (text: string, caret: number, hasSelection: boolean, composing: boolean) => {
      const o = optsRef.current;
      const eligible =
        o.enabled &&
        !hasSelection &&
        !composing &&
        text.trim() !== '' &&
        caret >= 0 &&
        caret <= text.length;
      const prev = draftRef.current;
      if (
        suggestionRef.current !== '' &&
        eligible &&
        prev.eligible &&
        prev.text === text &&
        prev.caret === caret
      ) {
        return; // select/keyup noise: nothing changed, keep the suggestion
      }
      draftRef.current = { text, caret, eligible, hasSelection, composing };
      clearTimer();
      if (eligible) {
        const rest = fromCache(cacheRef.current, o.contextKey, text.slice(0, caret));
        if (rest !== undefined) {
          setSuggestion(rest);
          return;
        }
      }
      cacheRef.current = undefined;
      pendingRef.current = false;
      setSuggestion('');
      if (!eligible) return;
      timerRef.current = setTimeout(() => {
        timerRef.current = undefined;
        fireRef.current();
      }, o.debounceMs ?? DEFAULT_DEBOUNCE_MS);
    },
    [clearTimer, setSuggestion],
  );

  const accept = useCallback(() => {
    const s = suggestionRef.current;
    cacheRef.current = undefined;
    setSuggestion('');
    return s;
  }, [setSuggestion]);

  const dismiss = useCallback(() => {
    clearTimer();
    pendingRef.current = false;
    cacheRef.current = undefined;
    setSuggestion('');
  }, [clearTimer, setSuggestion]);

  // not_ready sticks until the model is loaded again (enabled false -> true) or a refreshed
  // listing arrives (the recovery effect below).
  useEffect(() => {
    if (opts.enabled) return;
    epochRef.current++;
    clearTimer();
    pendingRef.current = false;
    notReadyRef.current = false;
    cacheRef.current = undefined;
    suggestionRef.current = '';
    setState({ suggestion: '', status: 'idle' });
  }, [opts.enabled, clearTimer]);

  // A different chat, token or model never shows the old suggestion, and the draft of the
  // old context is never sent with the new one: neither from a pause still running nor
  // queued behind the request in flight.
  useEffect(() => {
    epochRef.current++;
    clearTimer();
    pendingRef.current = false;
    cacheRef.current = undefined;
    setSuggestion('');
  }, [opts.contextKey, clearTimer, setSuggestion]);

  // Recovery: when the hook becomes enabled again (the listing reports the model loaded, a
  // stream ended), or a refreshed listing arrives while a 409 latched it, the latch is
  // cleared and the current draft is judged afresh, so an eligible draft is asked for once
  // after the pause without waiting for the next keystroke. Another 409 latches again until
  // the next listing. Not across a context change: the draft held then may be the old
  // chat's, and a new context is asked for on its own next report (a keystroke, the focus).
  // Declared after the context effect, which would otherwise cancel the pause it starts.
  const seenRef = useRef({
    enabled: opts.enabled,
    listingKey: opts.listingKey,
    contextKey: opts.contextKey,
  });
  useEffect(() => {
    const prev = seenRef.current;
    seenRef.current = {
      enabled: opts.enabled,
      listingKey: opts.listingKey,
      contextKey: opts.contextKey,
    };
    if (!opts.enabled || prev.contextKey !== opts.contextKey) return;
    const becameEnabled = !prev.enabled;
    const relistedWhileNotReady = prev.listingKey !== opts.listingKey && notReadyRef.current;
    if (!becameEnabled && !relistedWhileNotReady) return;
    // The status stays not_ready until the next answer settles it, so the hint does not
    // flicker off for the length of a request that is refused again.
    notReadyRef.current = false;
    const d = draftRef.current;
    onDraftChange(d.text, d.caret, d.hasSelection, d.composing);
  }, [opts.enabled, opts.listingKey, opts.contextKey, onDraftChange]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      clearTimer();
      ctrlRef.current?.abort();
    };
  }, [clearTimer]);

  return { ...state, onDraftChange, accept, dismiss };
}
