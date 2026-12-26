// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useRef } from 'react';
import { Typography } from '@mui/material';
import type { ChatContent } from '../shared/chatContent';
import type { Translation } from '../shared/types';
import { ChatMessage } from '../ChatMessage';
import type { ChatStore, ChatUiMessage } from './ChatStore';
import { lastShownIndex } from './chatDerivations';

// The tool messages that answer the calls of the assistant turn at `index`: the run of tool
// messages right after it.
function resultsOf(list: ChatUiMessage[], index: number): ChatUiMessage[] {
  const out: ChatUiMessage[] = [];
  for (let i = index + 1; i < list.length && list[i].role === 'tool'; i++) out.push(list[i]);
  return out;
}

function textOf(content: ChatContent): string | undefined {
  if (typeof content === 'string') return content;
  const textPart = content.find((part) => part.type === 'text');
  return textPart?.text;
}

// What one transcript row of Chat's message map derives from its place in the chat.
export interface ChatRowState {
  // The text of the user turn an assistant turn answers (a generated image's alt text).
  promptText: string | undefined;
  rowStreaming: boolean;
  rowPlayingOut: boolean;
  onRowAbortAudio: (() => void) | undefined;
  toolResults: ChatUiMessage[] | undefined;
  approvalOpen: boolean;
}

// A generated image's alt text is the prompt that produced it: the text of
// the user turn immediately preceding the assistant turn that rendered it.
export function chatRowState(
  messages: ChatUiMessage[],
  index: number,
  live: {
    isLast: boolean;
    streaming: boolean;
    audioLive: boolean;
    stop: () => void;
    abortAudio: () => void;
  },
  stableResults: (id: string, next: ChatUiMessage[]) => ChatUiMessage[],
): ChatRowState {
  const message = messages[index];
  const assistant = message.role === 'assistant';
  const previous = index > 0 ? messages[index - 1] : undefined;
  const promptText = assistant && previous?.role === 'user' ? textOf(previous.content) : undefined;
  const rowStreaming = live.streaming && live.isLast && assistant;
  const toolResults =
    assistant && message.toolCalls?.length
      ? stableResults(message.id, resultsOf(messages, index))
      : undefined;
  // The approval controls belong to the chat's open question: not once a later user
  // turn has denied it, nor while a run is going.
  const approvalOpen =
    message.pendingApproval !== undefined &&
    !live.streaming &&
    !messages.slice(index + 1).some((m) => m.role === 'user');
  // The audio controls outlive `streaming`: a completed streamed speech answer commits
  // (streaming goes false) while its Web-Audio tail is still playing out, and the Mute/
  // Stop controls must persist until it drains (#281, runAudioLive stays true through
  // the tail). So gate them on "the last assistant row AND still playing out (streaming
  // OR the audio is still live)", not on `rowStreaming` alone.
  const rowPlayingOut = live.isLast && assistant && (live.streaming || live.audioLive);
  // Abort depends on where the run is: the composer's own Stop (the cancel) while it
  // still generates, the tail-stop once it has committed and only its tail plays out,
  // and absent otherwise. A plain if/else-if rather than a nested ternary (Sonar
  // S3358).
  let onRowAbortAudio: (() => void) | undefined;
  if (rowStreaming) onRowAbortAudio = live.stop;
  else if (rowPlayingOut) onRowAbortAudio = live.abortAudio;
  return { promptText, rowStreaming, rowPlayingOut, onRowAbortAudio, toolResults, approvalOpen };
}

// The per-message actions of a row. Each is gated on the row's role and on what the thread
// can do, and each is a stable reference (the store's), so none defeats ChatMessage's memo.
function rowActionsOf(message: ChatUiMessage, c: ChatStore) {
  const handlers = c.handlersFor(message.id);
  const assistant = message.role === 'assistant';
  return {
    onEdit: message.role === 'user' ? handlers.onEdit : undefined,
    onRegenerate: assistant && !message.toolCalls?.length ? handlers.onRegenerate : undefined,
    // The refine of a generated image: only where it can run. attachMode
    // 'edit' is the composer's own gate (an image thread, a model whose
    // image_edit is served true), so the action is never offered for an
    // edit the endpoint would refuse; it moves only with a model switch,
    // never per token, so it does not defeat ChatMessage's memo.
    onRefine: assistant && c.attachMode === 'edit' ? handlers.onRefine : undefined,
    // The delete of a spoken answer's audio, per message like onRegenerate; the
    // row itself offers it only where audio is still stored.
    onDeleteAudio: assistant ? handlers.onDeleteAudio : undefined,
    // The re-synthesis of one spoken section of a not-stored voice answer (#324):
    // the store's one callback (it takes the section's text, so no per-message
    // cache), the same function until the speech model or voice changes, so it does
    // not defeat ChatMessage's memo. Undefined where no speech model resolves.
    onResynthSection: assistant ? c.onResynthSection : undefined,
  };
}

// The run-state props of a row, gated so only the row that owns the run sees them.
function rowRunStateOf(state: ChatRowState, c: ChatStore, onMuteAudio: (muted: boolean) => void) {
  const { rowStreaming, rowPlayingOut } = state;
  return {
    // kind/elapsedMs are only ever consulted while `streaming`
    // is also true (ChatMessage's pending-render guard), so
    // gate them the SAME way: every other row keeps a stable
    // `undefined` across renders. runElapsedMs in particular
    // is recomputed on every provider render and is a
    // different float essentially every time -- passed
    // unconditionally, it would change on EVERY row's props on
    // every token delta and defeat ChatMessage's memo for the
    // whole transcript during any live run, not just the row
    // actually in flight.
    //
    // c.runKind, NEVER c.chatKind: this prop describes the RUN
    // in flight, and chatKind is the thread-level guess that
    // drives the composer. Substituting it renders the image
    // wait state over an entire text run in a tab whose pin is
    // stale -- pinned by Chat.test.tsx's "renders no image wait
    // state while the run itself reports a text kind".
    kind: rowStreaming ? c.runKind : undefined,
    elapsedMs: rowStreaming ? c.runElapsedMs : undefined,
    // Gated into the one row that owns the audio, while it is still playing out
    // (through the committed tail, not just while streaming): the pending bubble
    // reads it before the commit, the saved player's tail controls after it. Every
    // other row keeps a stable `undefined`, so this never defeats their memo.
    audioLive: rowPlayingOut ? c.runAudioLive : undefined,
    audioMuted: rowPlayingOut ? c.runAudioMuted : undefined,
    // Mute is local playback only (reversible). Abort depends on where the run is:
    // while it still runs it is the composer's own Stop -- the cancel, whose canceled
    // `done` ends the bubble as a not-stored answer; once the run has committed and
    // only its tail is draining it is `abortAudio`, which just silences the tail and
    // leaves the stored answer and billing untouched. Both are stable references.
    onMuteAudio: rowPlayingOut ? onMuteAudio : undefined,
    onAbortAudio: state.onRowAbortAudio,
  };
}

// The transcript of the active chat: the empty note, or one ChatMessage row per message.
// The live speech bubble's Mute and tail-Stop arrive as stable references so they never
// defeat a row's memo.
export function ChatTranscriptRows({ t, c }: Readonly<{ t: Translation; c: ChatStore }>) {
  // The live speech bubble's Mute and tail-Stop, for the active chat: stable references (the
  // store's muteAudio/abortAudio are) so they never defeat a row's memo. Mute is the reversible
  // silence; onAbortAudio is the tail-stop used once the run has already committed and only its
  // streamed tail is still playing out -- while the run is still running, Abort is the composer's
  // own `stop` (the cancel) instead.
  const { activeChatId, muteAudio, abortAudio } = c;
  const onMuteAudio = useCallback(
    (muted: boolean) => {
      if (activeChatId) muteAudio(activeChatId, muted);
    },
    [activeChatId, muteAudio],
  );
  const onAbortAudio = useCallback(() => {
    if (activeChatId) abortAudio(activeChatId);
  }, [activeChatId, abortAudio]);
  // Per-row tool results, kept referentially stable while their messages are unchanged so a token
  // delta of the live row does not re-render every earlier row of a tool run (ChatMessage is memo).
  const resultsCache = useRef(new Map<string, ChatUiMessage[]>());
  function stableResults(id: string, next: ChatUiMessage[]): ChatUiMessage[] {
    const prev = resultsCache.current.get(id);
    if (prev?.length === next.length && prev.every((m, i) => m === next[i])) return prev;
    resultsCache.current.set(id, next);
    return next;
  }
  const lastShown = lastShownIndex(c.messages);
  return (
    <>
      {c.messages.length === 0 && (
        <Typography sx={{ color: 'var(--muted)', fontWeight: 700 }}>
          {t.emptyChatMessage}
        </Typography>
      )}
      {c.messages.map((message, index) => {
        // A tool message is the stored result of a call; it is shown inside the
        // assistant turn that made the call (tool-call blocks), not as a bubble.
        if (message.role === 'tool') return null;
        const state = chatRowState(
          c.messages,
          index,
          {
            // The last row shown: tool messages are hidden, so a tool round's own result
            // may trail the assistant turn that made the call, and that turn is the live
            // row.
            isLast: index === lastShown,
            streaming: c.streaming,
            audioLive: c.runAudioLive,
            stop: c.stop,
            abortAudio: onAbortAudio,
          },
          stableResults,
        );
        return (
          <ChatMessage
            key={message.id}
            t={t}
            role={message.role}
            content={message.content}
            turnId={message.id}
            promptText={state.promptText}
            reasoning={message.reasoning}
            reasoningMs={message.reasoningMs}
            spokenSections={message.spoken_sections}
            spokenSummary={message.spoken_summary}
            spokenSummaryStart={message.spoken_summary_start}
            ttftMs={message.ttftMs}
            tps={message.tps}
            tokensPerSecond={message.tokensPerSecond}
            streaming={state.rowStreaming}
            {...rowRunStateOf(state, c, onMuteAudio)}
            {...rowActionsOf(message, c)}
            toolCalls={message.toolCalls}
            toolResults={state.toolResults}
            pendingApproval={state.approvalOpen ? message.pendingApproval : undefined}
            onApprove={state.approvalOpen && c.canAnswerApprovals ? c.answerApprovals : undefined}
            canRun={c.modelAvailable}
          />
        );
      })}
    </>
  );
}
