// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The live state of one agent chat (spec §4): the stored document, the chat's event stream
// (GET /chats/{id}/events, which follows the session whoever prompts it: a portal run, a task,
// an editor over ACP), the agent's pending requests and the actions that steer the session.
//
// The server owns the transcript of an agent chat; this hook never writes it. The stored
// document is fetched, the live turn is built from the stream's updates and laid over the
// document's checkpointed tail (displayMessages). A turn's end reloads the document, which is
// the canonical record.

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { PortalApiError, type PortalApi } from '../../api';
import {
  agentMessagesOf,
  buildTurn,
  configOptionsOf,
  displayMessages,
  emptySessionInfo,
  mapUpdate,
  newAgentTurn,
  sessionInfoOf,
  type AgentDocMessage,
  type AgentSessionInfo,
  type AgentTurn,
} from './agentDoc';
import type { AgentPending } from './AgentBlocks';

export type AgentChatApi = Pick<
  PortalApi,
  | 'chat'
  | 'startAgentChatRun'
  | 'postAgentDecisions'
  | 'stopAgentSession'
  | 'setAgentSessionConfig'
  | 'cancelChatRun'
> &
  // Finds the portal run of a turn this tab did not start (another tab, a reload); reads the sync
  // state of the instance's file roots.
  Partial<Pick<PortalApi, 'activeChatRuns' | 'chatSync'>>;

export type AgentChatSettings = {
  templateId: string;
  sessionId: string;
  tokenId: string;
  repo: { url: string; ref: string } | null;
  vaultIds: string[];
  model: string;
};

export type AgentStartParams = {
  templateId: string;
  tokenId: string;
  repo?: { url: string; ref: string };
  vaultIds?: string[];
  // Omitted: the agent default (or the chat's stored model while it is still reachable).
  model?: string;
};

export type AgentSessionView = { state: string; endReason: string; detail: string };

const NO_SETTINGS: AgentChatSettings = {
  templateId: '',
  sessionId: '',
  tokenId: '',
  repo: null,
  vaultIds: [],
  model: '',
};

function settingsOf(content: unknown): AgentChatSettings {
  const raw = (content as { settings?: Record<string, unknown> } | null)?.settings ?? {};
  const s = (k: string) => (typeof raw[k] === 'string' ? (raw[k] as string) : '');
  const repo = raw.repo as { url?: unknown; ref?: unknown } | undefined;
  const text = (v: unknown) => (typeof v === 'string' ? v : '');
  return {
    templateId: s('agent_template_id'),
    sessionId: s('agent_session_id'),
    tokenId: s('run_as_token_id'),
    repo: repo ? { url: text(repo.url), ref: text(repo.ref) } : null,
    vaultIds: Array.isArray(raw.vault_entry_ids)
      ? (raw.vault_entry_ids as unknown[]).filter((v): v is string => typeof v === 'string')
      : [],
    model: s('model'),
  };
}

type PendingWire = { request_id: string; kind: string; params: unknown };
type SnapshotWire = {
  status?: string;
  state?: string;
  end_reason?: string;
  config_options?: unknown;
  pending?: PendingWire[];
  live?: { updates?: unknown[] };
  elapsed_ms?: number;
};

const RECONNECT_MS = 3000;
const MAX_RECONNECTS = 5;

function isEnded(state: string): boolean {
  return state === 'ended' || state === 'failed';
}

// answered_elsewhere: another frontend answered a request first. turn_not_cancelable: the running
// turn has no portal run (a task or an editor prompted it), so only stopping the session ends it.
export type AgentChatNotice = 'answered_elsewhere' | 'turn_not_cancelable';

export type AgentChat = {
  loaded: boolean;
  settings: AgentChatSettings;
  messages: AgentDocMessage[];
  pending: AgentPending[];
  session: AgentSessionView;
  info: AgentSessionInfo;
  // A turn runs: the composer waits, the status bar shows the clock.
  turnActive: boolean;
  turnAnchor: { ms: number; at: number } | null;
  // Sends the prompt (the first send of a draft starts the session with `start`).
  send: (text: string, start?: AgentStartParams, newSession?: boolean) => Promise<boolean>;
  answerPermission: (requestId: string, optionId: string) => Promise<void>;
  answerElicitation: (requestId: string, response: unknown) => Promise<void>;
  stop: () => Promise<void>;
  // Cancels the running turn (ACP session/cancel through its portal run); the session stays.
  cancelTurn: () => Promise<void>;
  // Sets one config option of the session (the status bar's selects).
  setConfig: (configId: string, value: string) => Promise<void>;
  // The stream could not be reattached after several tries; retryStream tries again.
  streamLost: boolean;
  retryStream: () => void;
};

export function useAgentChat(
  api: AgentChatApi,
  chatId: string | null,
  onError: (err: unknown) => void,
  onNotice: (kind: AgentChatNotice) => void,
): AgentChat {
  const [loaded, setLoaded] = useState(false);
  const [doc, setDoc] = useState<AgentDocMessage[]>([]);
  const [settings, setSettings] = useState<AgentChatSettings>(NO_SETTINGS);
  const [pending, setPending] = useState<AgentPending[]>([]);
  const [session, setSession] = useState<AgentSessionView>({
    state: '',
    endReason: '',
    detail: '',
  });
  const [info, setInfo] = useState<AgentSessionInfo>(emptySessionInfo);
  const [turnActive, setTurnActive] = useState(false);
  const [turnAnchor, setTurnAnchor] = useState<{ ms: number; at: number } | null>(null);
  const [liveShown, setLiveShown] = useState(false);
  const [liveVersion, setLiveVersion] = useState(0);
  const [streamLost, setStreamLost] = useState(false);
  // Bumped to reload the document and reattach the stream (a session start or a new session).
  const [epoch, setEpoch] = useState(0);
  const liveRef = useRef<AgentTurn | null>(null);
  // The portal run of the turn this tab started (startAgentChatRun's run_id); '' when none.
  const runIdRef = useRef('');
  // This tab sent the running turn's prompt (set before the request): its send already marked
  // the turn active and reloads the document, so the prompting state must not start it again.
  const ownTurnRef = useRef(false);
  const docSeqRef = useRef(0);
  const settingsRef = useRef(settings);
  const apiRef = useRef(api);
  const onErrorRef = useRef(onError);
  const onNoticeRef = useRef(onNotice);
  useEffect(() => {
    settingsRef.current = settings;
    apiRef.current = api;
    onErrorRef.current = onError;
    onNoticeRef.current = onNotice;
  });

  // Loads the stored document; a load superseded by a newer one is dropped (null).
  const reload = useCallback(async (id: string) => {
    const seq = ++docSeqRef.current;
    const full = await apiRef.current.chat(id);
    if (seq !== docSeqRef.current) return null;
    setDoc(agentMessagesOf(full.content));
    const s = settingsOf(full.content);
    settingsRef.current = s;
    setSettings(s);
    return s;
  }, []);

  useEffect(() => {
    // A chat switch starts from nothing: nothing of the previous chat may show.
    liveRef.current = null;
    runIdRef.current = '';
    ownTurnRef.current = false;
    setLoaded(false);
    setDoc([]);
    setSettings(NO_SETTINGS);
    setPending([]);
    setSession({ state: '', endReason: '', detail: '' });
    setInfo(emptySessionInfo);
    setTurnActive(false);
    setTurnAnchor(null);
    setLiveShown(false);
    setStreamLost(false);
    if (!chatId) return;
    let disposed = false;
    let finished = false;
    let failures = 0;
    let es: EventSource | null = null;
    let timer: ReturnType<typeof setTimeout> | null = null;
    const bump = () => setLiveVersion((v) => v + 1);

    // The live turn took over: reload the document first (it holds the turn's prompt), then
    // show the live messages over its tail.
    const showLive = () => {
      void reload(chatId)
        .then((s) => {
          if (s && !disposed) setLiveShown(true);
        })
        .catch(() => {});
    };
    const endTurn = () => {
      // The turn is over whether or not the reload worked: a failed reload is reported, but the
      // live turn goes and the composer is usable again (the next reload shows the stored turn).
      void reload(chatId)
        .then((s) => ({ superseded: s === null }))
        .catch((err: unknown) => {
          if (!disposed) onErrorRef.current(err);
          return { superseded: false };
        })
        .then(({ superseded }) => {
          // A reload a newer one superseded leaves the turn to that one.
          if (disposed || superseded) return;
          liveRef.current = null;
          runIdRef.current = '';
          ownTurnRef.current = false;
          setLiveShown(false);
          setTurnActive(false);
          bump();
        });
    };

    const onSnapshot = (e: Event) => {
      failures = 0;
      const snap = JSON.parse((e as MessageEvent).data) as SnapshotWire;
      setSession({ state: snap.state ?? '', endReason: snap.end_reason ?? '', detail: '' });
      setInfo((prev) => ({ ...prev, configOptions: configOptionsOf(snap.config_options) }));
      setPending(
        (snap.pending ?? []).map((p) => ({
          requestId: p.request_id,
          kind: p.kind === 'elicitation' ? 'elicitation' : 'permission',
          params: p.params,
        })),
      );
      if (snap.live) {
        liveRef.current = buildTurn(snap.live.updates ?? []);
        setTurnActive(true);
        setTurnAnchor({ ms: snap.elapsed_ms ?? 0, at: Date.now() });
        bump();
        showLive();
      } else {
        liveRef.current = null;
        setTurnActive(false);
        setLiveShown(false);
        bump();
        void reload(chatId).catch(() => {});
      }
    };
    const onUpdate = (e: Event) => {
      const { update } = JSON.parse((e as MessageEvent).data) as { update: unknown };
      setInfo((prev) => sessionInfoOf(prev, update));
      // A prompt echo leads a turn with the user's text. The stored document holds that prompt
      // (with its origin) and the live turn's start reloads it, so the echo would show it twice,
      // the copy badged "via ACP". The server drops echoes for portal streams; this is the
      // client's half of the same rule.
      if (isPromptEcho(liveRef.current, update)) return;
      const first = liveRef.current === null;
      const turn = liveRef.current ?? newAgentTurn();
      liveRef.current = turn;
      if (first) {
        setTurnActive(true);
        setTurnAnchor((a) => a ?? { ms: 0, at: Date.now() });
      }
      if (mapUpdate(turn, update)) bump();
      if (first) showLive();
    };
    const onRequest = (kind: AgentPending['kind']) => (e: Event) => {
      const d = JSON.parse((e as MessageEvent).data) as { request_id: string; params: unknown };
      setPending((prev) => withPending(prev, { requestId: d.request_id, kind, params: d.params }));
    };
    const onResolved = (e: Event) => {
      const d = JSON.parse((e as MessageEvent).data) as { request_id: string };
      setPending((prev) => prev.filter((p) => p.requestId !== d.request_id));
    };
    const onState = (e: Event) => {
      const d = JSON.parse((e as MessageEvent).data) as {
        state?: string;
        end_reason?: string;
        detail?: string;
      };
      setSession({ state: d.state ?? '', endReason: d.end_reason ?? '', detail: d.detail ?? '' });
      // A turn prompted elsewhere (an editor, another tab, a task) starts here: the prompt echo is
      // not forwarded, so without this the turn would show only with the agent's first update.
      // Like the echo did: the turn is live, its clock runs, and the reload shows the stored
      // prompt. This tab's own prompt already did all of that in send.
      if (d.state === 'prompting' && liveRef.current === null && !ownTurnRef.current) {
        liveRef.current = newAgentTurn();
        setTurnActive(true);
        setTurnAnchor((a) => a ?? { ms: 0, at: Date.now() });
        bump();
        showLive();
      }
    };
    const onTurnEnd = () => {
      setTurnAnchor(null);
      endTurn();
    };
    const onDone = (e: Event) => {
      finished = true;
      es?.close();
      const d = JSON.parse((e as MessageEvent).data) as { end_reason?: string; error?: string };
      setSession((prev) => ({
        state: prev.state === 'failed' ? 'failed' : 'ended',
        endReason: d.end_reason ?? prev.endReason,
        detail: prev.detail || d.error || '',
      }));
      setPending([]);
      setTurnAnchor(null);
      endTurn();
    };

    const open = () => {
      es = new EventSource(`/api/portal/chats/${encodeURIComponent(chatId)}/events`);
      es.addEventListener('snapshot', onSnapshot);
      es.addEventListener('agent_update', onUpdate);
      es.addEventListener('agent_permission', onRequest('permission'));
      es.addEventListener('agent_elicitation', onRequest('elicitation'));
      es.addEventListener('agent_permission_resolved', onResolved);
      es.addEventListener('agent_state', onState);
      es.addEventListener('agent_turn_end', onTurnEnd);
      es.addEventListener('done', onDone);
      // A stream the hub dropped (a slow client) or a refused attach closes: attach again for a
      // fresh snapshot. The browser reconnects a dropped connection by itself; a CLOSED one
      // (an HTTP error answer) is reopened here, a few times.
      es.onerror = () => {
        if (finished || disposed || es?.readyState !== EventSource.CLOSED) return;
        es.close();
        if (failures++ >= MAX_RECONNECTS) {
          setStreamLost(true);
          return;
        }
        timer = setTimeout(open, RECONNECT_MS);
      };
    };

    void (async () => {
      let s: AgentChatSettings | null = null;
      try {
        s = await reload(chatId);
      } catch (err) {
        if (!disposed) onErrorRef.current(err);
      }
      if (disposed) return;
      setLoaded(true);
      if (s?.sessionId) open();
    })();

    return () => {
      disposed = true;
      if (timer) clearTimeout(timer);
      es?.close();
    };
  }, [chatId, epoch, reload]);

  const messages = useMemo(
    () => displayMessages(doc, liveShown ? liveRef.current : null),
    // liveVersion stands for the mutations of the live turn.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [doc, liveShown, liveVersion],
  );

  const send = useCallback(
    async (text: string, start?: AgentStartParams, newSession = false) => {
      if (!chatId) return false;
      const s = settingsRef.current;
      const templateId = start?.templateId ?? s.templateId;
      const tokenId = start?.tokenId ?? s.tokenId;
      let runId = '';
      ownTurnRef.current = true;
      try {
        runIdRef.current = '';
        const run = await apiRef.current.startAgentChatRun(chatId, {
          user_message: text,
          ...(newSession ? { new_session: true } : {}),
          settings: {
            agent_template_id: templateId,
            run_as_token_id: tokenId,
            ...(start?.model ? { model: start.model } : {}),
            ...(start?.repo ? { repo: start.repo } : {}),
            ...(start?.vaultIds ? { vault_entry_ids: start.vaultIds } : {}),
          },
        });
        runId = run.run_id;
      } catch (err) {
        if (err instanceof PortalApiError && err.code === 'portal.agent_session_ended') {
          setSession((prev) => ({ ...prev, state: 'ended' }));
        }
        ownTurnRef.current = false;
        onErrorRef.current(err);
        return false;
      }
      runIdRef.current = runId;
      setTurnActive(true);
      setTurnAnchor({ ms: 0, at: Date.now() });
      if (!s.sessionId || newSession) {
        // A session was started: reload the (now bound) document and attach to it.
        setSession({ state: 'starting', endReason: '', detail: '' });
        setPending([]);
        setEpoch((n) => n + 1);
      } else {
        void reload(chatId).catch(() => {});
      }
      return true;
    },
    [chatId, reload],
  );

  const answer = useCallback(
    async (requestId: string, body: { option_id?: string; response?: unknown }) => {
      if (!chatId) return;
      try {
        await apiRef.current.postAgentDecisions(chatId, {
          decisions: [{ call_id: requestId, ...body }],
        });
      } catch (err) {
        if (err instanceof PortalApiError && err.code === 'chat.no_pending_approval') {
          // Answered elsewhere (another frontend was first): the card goes, nothing is wrong.
          setPending((prev) => prev.filter((p) => p.requestId !== requestId));
          onNoticeRef.current('answered_elsewhere');
          return;
        }
        onErrorRef.current(err);
        return;
      }
      setPending((prev) => prev.filter((p) => p.requestId !== requestId));
    },
    [chatId],
  );

  const answerPermission = useCallback(
    (requestId: string, optionId: string) => answer(requestId, { option_id: optionId }),
    [answer],
  );
  const answerElicitation = useCallback(
    (requestId: string, response: unknown) => answer(requestId, { response }),
    [answer],
  );

  const stop = useCallback(async () => {
    const id = settingsRef.current.sessionId;
    if (!id) return;
    try {
      await apiRef.current.stopAgentSession(id);
    } catch (err) {
      onErrorRef.current(err);
    }
  }, []);

  const cancelTurn = useCallback(async () => {
    if (!chatId) return;
    let runId = runIdRef.current;
    try {
      if (!runId && apiRef.current.activeChatRuns) {
        const { data } = await apiRef.current.activeChatRuns();
        runId = data.find((r) => r.chat_id === chatId && r.kind === 'agent')?.run_id ?? '';
      }
      if (!runId) {
        onNoticeRef.current('turn_not_cancelable');
        return;
      }
      await apiRef.current.cancelChatRun(chatId, runId);
    } catch (err) {
      if (err instanceof PortalApiError && err.code === 'portal.chat_run_not_found') {
        // The run ended meanwhile, or the turn is no portal run's.
        onNoticeRef.current('turn_not_cancelable');
        return;
      }
      onErrorRef.current(err);
    }
  }, [chatId]);

  const setConfig = useCallback(async (configId: string, value: string) => {
    const id = settingsRef.current.sessionId;
    if (!id) return;
    try {
      await apiRef.current.setAgentSessionConfig(id, configId, value);
    } catch (err) {
      onErrorRef.current(err);
      return;
    }
    setInfo((prev) => ({
      ...prev,
      configOptions: prev.configOptions.map((o) =>
        o.id === configId ? { ...o, currentValue: value } : o,
      ),
    }));
  }, []);

  const retryStream = useCallback(() => setEpoch((n) => n + 1), []);

  return {
    streamLost,
    retryStream,
    setConfig,
    loaded,
    settings,
    messages,
    pending,
    session,
    info,
    turnActive,
    turnAnchor,
    send,
    answerPermission,
    answerElicitation,
    stop,
    cancelTurn,
  };
}

// isPromptEcho: a user_message_chunk that would open the live turn (no assistant message yet).
function isPromptEcho(turn: AgentTurn | null, update: unknown): boolean {
  if ((update as { sessionUpdate?: unknown } | null)?.sessionUpdate !== 'user_message_chunk') {
    return false;
  }
  return !turn?.messages.some((m) => m.role === 'assistant');
}

// The pending requests with one more: a request already listed (a replay after a reconnect)
// is not added twice.
function withPending(prev: AgentPending[], request: AgentPending): AgentPending[] {
  if (prev.some((p) => p.requestId === request.requestId)) return prev;
  return [...prev, request];
}

export { isEnded as agentSessionEnded };
