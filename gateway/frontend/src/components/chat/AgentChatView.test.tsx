// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PortalApiError, type PortalToken } from '../../api';
import { messages } from '../../i18n';
import { AgentChatView } from './AgentChatView';
import { agentParentTokens, parentTokenHelp } from './AgentStartPanel';
import type { AgentChatApi } from './useAgentChat';

const t = messages.en;

class FakeEventSource {
  static instances: FakeEventSource[] = [];
  static CLOSED = 2;
  readyState = 1;
  onerror: (() => void) | null = null;
  listeners = new Map<string, ((e: MessageEvent) => void)[]>();
  closed = false;
  constructor(public url: string) {
    FakeEventSource.instances.push(this);
  }
  addEventListener(name: string, fn: (e: MessageEvent) => void) {
    this.listeners.set(name, [...(this.listeners.get(name) ?? []), fn]);
  }
  close() {
    this.closed = true;
    this.readyState = 2;
  }
  emit(name: string, data: unknown) {
    act(() => {
      for (const fn of this.listeners.get(name) ?? []) {
        fn(new MessageEvent(name, { data: JSON.stringify(data) }));
      }
    });
  }
}

function content(settings: Record<string, unknown>, msgs: unknown[] = []) {
  return { settings, messages: msgs };
}

const boundSettings = {
  agent_template_id: 'agt_1',
  agent_session_id: 'ags_1',
  run_as_token_id: 'tok_1',
};

function makeApi(doc: unknown, extra: Partial<AgentChatApi> = {}): AgentChatApi {
  return {
    chat: vi.fn().mockResolvedValue({ id: 'chat_1', title: '', content: doc }),
    startAgentChatRun: vi
      .fn()
      .mockResolvedValue({ run_id: 'r', chat_id: 'chat_1', status: 'running' }),
    postAgentDecisions: vi.fn().mockResolvedValue({ ok: true }),
    stopAgentSession: vi.fn().mockResolvedValue({}),
    setAgentSessionConfig: vi.fn().mockResolvedValue({ ok: true }),
    ...extra,
  } as unknown as AgentChatApi;
}

function renderView(api: AgentChatApi, props: Partial<Parameters<typeof AgentChatView>[0]> = {}) {
  const onError = vi.fn();
  const onNotice = vi.fn();
  const onStarting = vi.fn();
  const onStartFailed = vi.fn();
  render(
    <AgentChatView
      t={t}
      api={api}
      chatId="chat_1"
      template={null}
      tokens={[]}
      loadVaultEntries={() => Promise.resolve([])}
      fetchModels={() => Promise.resolve([])}
      onStarting={onStarting}
      onStartFailed={onStartFailed}
      onError={onError}
      onNotice={onNotice}
      {...props}
    />,
  );
  return { onError, onNotice, onStarting, onStartFailed };
}

const permission = {
  request_id: 'req_1',
  params: {
    toolCall: { toolCallId: 'tc1', title: 'Run tests', kind: 'execute' },
    options: [
      { optionId: 'o1', name: 'Allow', kind: 'allow_once' },
      { optionId: 'o2', name: 'Custom thing', kind: 'other_kind' },
    ],
  },
};

async function attached() {
  await waitFor(() => expect(FakeEventSource.instances).toHaveLength(1));
  return FakeEventSource.instances[0];
}

describe('AgentChatView', () => {
  beforeEach(() => {
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);
  });
  afterEach(() => vi.unstubAllGlobals());

  it('attaches to the chat event stream and posts a permission answer', async () => {
    const api = makeApi(content(boundSettings));
    renderView(api);
    const es = await attached();
    expect(es.url).toBe('/api/portal/chats/chat_1/events');
    es.emit('snapshot', { state: 'prompting', pending: [], status: 'idle' });
    es.emit('agent_permission', permission);
    expect(await screen.findByTestId('agent-permission')).toBeInTheDocument();
    // An unknown kind shows the agent's own name.
    expect(screen.getByText('Custom thing')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: t.agentPermissionAllowOnce }));
    await waitFor(() =>
      expect(api.postAgentDecisions).toHaveBeenCalledWith('chat_1', {
        decisions: [{ call_id: 'req_1', option_id: 'o1' }],
      }),
    );
    await waitFor(() => expect(screen.queryByTestId('agent-permission')).toBeNull());
  });

  it('drops a resolved card without posting anything', async () => {
    const api = makeApi(content(boundSettings));
    renderView(api);
    const es = await attached();
    es.emit('snapshot', { state: 'awaiting_permission', pending: [], status: 'running' });
    es.emit('agent_permission', permission);
    await screen.findByTestId('agent-permission');
    es.emit('agent_permission_resolved', {
      request_id: 'req_1',
      outcome: { outcome: 'cancelled' },
    });
    await waitFor(() => expect(screen.queryByTestId('agent-permission')).toBeNull());
    expect(api.postAgentDecisions).not.toHaveBeenCalled();
  });

  it('disables the card buttons while an answer is on its way', async () => {
    let release: () => void = () => {};
    const api = makeApi(content(boundSettings), {
      postAgentDecisions: vi.fn(
        () =>
          new Promise<{ ok: boolean }>((resolve) => {
            release = () => resolve({ ok: true });
          }),
      ),
    });
    renderView(api);
    const es = await attached();
    es.emit('snapshot', { state: 'awaiting_permission', pending: [] });
    es.emit('agent_permission', permission);
    const allow = await screen.findByRole('button', { name: t.agentPermissionAllowOnce });
    fireEvent.click(allow);
    fireEvent.click(allow);
    expect(allow).toBeDisabled();
    expect(api.postAgentDecisions).toHaveBeenCalledTimes(1);
    release();
    await waitFor(() => expect(screen.queryByTestId('agent-permission')).toBeNull());
  });

  it('sets a config option from the status bar select', async () => {
    const api = makeApi(content(boundSettings));
    renderView(api);
    const es = await attached();
    es.emit('snapshot', {
      state: 'ready',
      pending: [],
      config_options: [
        {
          id: 'model',
          name: 'Model',
          type: 'select',
          currentValue: 'a',
          options: [
            { value: 'a', name: 'Alpha' },
            { value: 'b', name: 'Beta' },
          ],
        },
      ],
    });
    fireEvent.mouseDown(await screen.findByRole('combobox', { name: 'Model' }));
    fireEvent.click(await screen.findByRole('option', { name: 'Beta' }));
    await waitFor(() =>
      expect(api.setAgentSessionConfig).toHaveBeenCalledWith('ags_1', 'model', 'b'),
    );
    expect(await screen.findByRole('combobox', { name: 'Model' })).toHaveTextContent('Beta');
  });

  it('polls the sync state of a live session and stops once it ended', async () => {
    const chatSync = vi.fn().mockResolvedValue([
      {
        root: '/me',
        mode: 'live',
        path: 'relay',
        rtt_ms: 12,
        pending_local: 0,
        last_push: null,
        last_pull: null,
        conflicts: 0,
        paused: false,
        error: '',
      },
    ]);
    const api = makeApi(content(boundSettings), { chatSync });
    renderView(api);
    const es = await attached();
    // Not before the stream told the session's state.
    expect(chatSync).not.toHaveBeenCalled();
    es.emit('snapshot', { state: 'ready', pending: [] });
    const chip = await screen.findByTestId('agent-sync-chip');
    expect(chatSync).toHaveBeenCalledWith('chat_1');
    expect(chip).toHaveTextContent(t.agentSyncRelay);
    es.emit('agent_state', { state: 'ended', end_reason: 'user_stopped' });
    await waitFor(() => expect(screen.queryByTestId('agent-sync-chip')).toBeNull());
  });

  it('ends the turn and reports when the reload at its end fails', async () => {
    const chat = vi
      .fn()
      .mockResolvedValueOnce({ id: 'chat_1', content: content(boundSettings) })
      .mockResolvedValueOnce({ id: 'chat_1', content: content(boundSettings) })
      .mockRejectedValue(new Error('boom'));
    const { onError } = renderView(makeApi(content(boundSettings), { chat } as never));
    const es = await attached();
    es.emit('snapshot', {
      state: 'prompting',
      pending: [],
      live: { updates: [] },
      status: 'running',
    });
    await waitFor(() => expect(screen.getByLabelText(t.agentComposerLabel)).toBeDisabled());
    es.emit('agent_turn_end', { status: 'completed' });
    await waitFor(() => expect(onError).toHaveBeenCalled());
    await waitFor(() => expect(screen.getByLabelText(t.agentComposerLabel)).not.toBeDisabled());
  });

  it('shows a hint with a retry after the stream could not be reattached', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      renderView(makeApi(content(boundSettings)));
      let es = await attached();
      for (let i = 0; i < 6; i++) {
        es.readyState = FakeEventSource.CLOSED;
        act(() => es.onerror?.());
        await act(async () => {
          await vi.advanceTimersByTimeAsync(3100);
        });
        es = FakeEventSource.instances[FakeEventSource.instances.length - 1];
      }
      expect(await screen.findByText(t.agentStreamLost)).toBeInTheDocument();
      const before = FakeEventSource.instances.length;
      fireEvent.click(screen.getByRole('button', { name: t.agentStreamRetry }));
      await waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(before));
    } finally {
      vi.useRealTimers();
    }
  });

  it('treats an already answered request as answered elsewhere', async () => {
    const api = makeApi(content(boundSettings), {
      postAgentDecisions: vi
        .fn()
        .mockRejectedValue(new PortalApiError(409, 'chat.no_pending_approval', 'gone')),
    });
    const { onError, onNotice } = renderView(api);
    const es = await attached();
    es.emit('snapshot', {
      state: 'awaiting_permission',
      pending: [permission].map((p) => ({ ...p, kind: 'permission' })),
    });
    fireEvent.click(await screen.findByRole('button', { name: t.agentPermissionAllowOnce }));
    await waitFor(() => expect(onNotice).toHaveBeenCalled());
    expect(onError).not.toHaveBeenCalled();
    expect(screen.queryByTestId('agent-permission')).toBeNull();
  });

  it('renders a gateway MCP approval as a permission card', async () => {
    const api = makeApi(content(boundSettings));
    renderView(api);
    const es = await attached();
    es.emit('snapshot', { state: 'awaiting_permission', pending: [] });
    es.emit('agent_permission', {
      request_id: 'gw1',
      params: {
        _meta: { 'op-ai-gateway': { source: 'mcp' } },
        toolCall: { toolCallId: 'gw_mcp_1', title: 'srv: tool' },
        options: [{ optionId: 'allow_once', name: 'Allow once', kind: 'allow_once' }],
      },
    });
    expect(await screen.findByText(t.agentPermissionMcp)).toBeInTheDocument();
    expect(screen.getByText('srv: tool')).toBeInTheDocument();
  });

  it('answers a form elicitation with accept and content, or cancel', async () => {
    const api = makeApi(content(boundSettings));
    renderView(api);
    const es = await attached();
    es.emit('snapshot', { state: 'awaiting_permission', pending: [] });
    es.emit('agent_elicitation', {
      request_id: 'el1',
      params: {
        mode: 'form',
        message: 'Name?',
        requestedSchema: {
          type: 'object',
          required: ['n'],
          properties: { n: { type: 'string', title: 'Name' } },
        },
      },
    });
    const submit = await screen.findByRole('button', { name: t.agentElicitationSubmit });
    expect(submit).toBeDisabled();
    fireEvent.change(screen.getByLabelText(/Name/), { target: { value: 'Ada' } });
    fireEvent.click(submit);
    await waitFor(() =>
      expect(api.postAgentDecisions).toHaveBeenCalledWith('chat_1', {
        decisions: [{ call_id: 'el1', response: { action: 'accept', content: { n: 'Ada' } } }],
      }),
    );
  });

  it('shows live updates over the stored document and ends the turn with a reload', async () => {
    const doc = content(boundSettings, [
      { id: 'u1', role: 'user', turn_id: 'u1', agent: true, content: 'go' },
      { id: 'u1_0', role: 'assistant', turn_id: 'u1', agent: true, content: '', status: 'pending' },
    ]);
    const done = content(boundSettings, [
      { id: 'u1', role: 'user', turn_id: 'u1', agent: true, content: 'go' },
      {
        id: 'u1_0',
        role: 'assistant',
        turn_id: 'u1',
        agent: true,
        content: 'Hello',
        status: 'complete',
        stop_reason: 'end_turn',
      },
    ]);
    const chat = vi
      .fn()
      .mockResolvedValueOnce({ id: 'chat_1', content: doc })
      .mockResolvedValue({ id: 'chat_1', content: done });
    renderView(makeApi(doc, { chat } as unknown as Partial<AgentChatApi>));
    const es = await attached();
    es.emit('snapshot', {
      state: 'prompting',
      pending: [],
      status: 'running',
      live: { updates: [] },
    });
    es.emit('agent_update', {
      update: { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: 'Hel' } },
    });
    expect(await screen.findByText('Hel')).toBeInTheDocument();
    es.emit('agent_update', {
      update: {
        sessionUpdate: 'tool_call',
        toolCallId: 'c1',
        title: 'Read x',
        kind: 'read',
        status: 'pending',
      },
    });
    expect(await screen.findByTestId('agent-tool')).toHaveTextContent('Read x');
    es.emit('agent_turn_end', { status: 'completed', stop_reason: 'end_turn' });
    expect(await screen.findByText('Hello')).toBeInTheDocument();
    expect(await screen.findByTestId('agent-stop-reason')).toHaveTextContent(t.agentStopEndTurn);
  });

  it('shows a portal prompt once during a live turn, without the ACP badge', async () => {
    // The stored document already holds the prompt (the live turn's start reloads it); a prompt
    // echo on the stream must not add a second copy badged as coming from an editor.
    const doc = content(boundSettings, [
      { id: 'u1', role: 'user', turn_id: 'u1', agent: true, content: 'go now' },
      { id: 'u1_0', role: 'assistant', turn_id: 'u1', agent: true, content: '', status: 'pending' },
    ]);
    renderView(makeApi(doc));
    const es = await attached();
    es.emit('snapshot', {
      state: 'prompting',
      pending: [],
      status: 'running',
      live: { updates: [] },
    });
    es.emit('agent_update', {
      update: { sessionUpdate: 'user_message_chunk', content: { type: 'text', text: 'go now' } },
    });
    es.emit('agent_update', {
      update: { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: 'Working' } },
    });
    expect(await screen.findByText('Working')).toBeInTheDocument();
    expect(screen.getAllByText('go now')).toHaveLength(1);
    expect(screen.getAllByTestId('agent-user-message')).toHaveLength(1);
    expect(screen.queryByTestId('agent-origin-badge')).toBeNull();
  });

  it('starts the live turn on the prompting state of a turn prompted elsewhere', async () => {
    // An editor (or another tab, or a task) prompts: the echo is not forwarded, so the
    // prompting state is the turn's start. The stored prompt shows and the composer waits.
    const before = content(boundSettings);
    const after = content(boundSettings, [
      { id: 'u1', role: 'user', turn_id: 'u1', content: 'from editor', origin: 'acp' },
      { id: 'u1_0', role: 'assistant', turn_id: 'u1', content: '', status: 'pending' },
    ]);
    const chat = vi
      .fn()
      .mockResolvedValueOnce({ id: 'chat_1', content: before })
      .mockResolvedValueOnce({ id: 'chat_1', content: before })
      .mockResolvedValue({ id: 'chat_1', content: after });
    renderView(makeApi(before, { chat } as unknown as Partial<AgentChatApi>));
    const es = await attached();
    es.emit('snapshot', { state: 'ready', pending: [] });
    await waitFor(() => expect(chat).toHaveBeenCalledTimes(2));
    expect(await screen.findByLabelText(t.agentComposerLabel)).not.toBeDisabled();
    es.emit('agent_state', { state: 'prompting' });
    expect(await screen.findByText('from editor')).toBeInTheDocument();
    expect(screen.getByLabelText(t.agentComposerLabel)).toBeDisabled();
    expect(screen.getByTestId('agent-elapsed')).toBeInTheDocument();
    expect(chat).toHaveBeenCalledTimes(3);
  });

  it("does not start a second turn on the prompting state of this tab's own prompt", async () => {
    const chat = vi.fn().mockResolvedValue({ id: 'chat_1', content: content(boundSettings) });
    const api = makeApi(content(boundSettings), { chat } as unknown as Partial<AgentChatApi>);
    renderView(api);
    const es = await attached();
    es.emit('snapshot', { state: 'ready', pending: [] });
    await waitFor(() => expect(chat).toHaveBeenCalledTimes(2));
    fireEvent.change(await screen.findByLabelText(t.agentComposerLabel), {
      target: { value: 'mine' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.agentSend }));
    await waitFor(() => expect(api.startAgentChatRun).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(chat).toHaveBeenCalledTimes(3));
    es.emit('agent_state', { state: 'prompting' });
    // The send already started the turn and reloaded; the state starts nothing more.
    await new Promise((r) => setTimeout(r, 50));
    expect(chat).toHaveBeenCalledTimes(3);
    expect(screen.getByLabelText(t.agentComposerLabel)).toBeDisabled();
  });

  it('cancels the running turn through the run it started, apart from stopping the session', async () => {
    const cancelChatRun = vi.fn().mockResolvedValue({ ok: true });
    const api = makeApi(content(boundSettings), {
      startAgentChatRun: vi
        .fn()
        .mockResolvedValue({ run_id: 'run_7', chat_id: 'chat_1', status: 'running' }),
      cancelChatRun,
    } as unknown as Partial<AgentChatApi>);
    renderView(api);
    const es = await attached();
    es.emit('snapshot', { state: 'ready', pending: [] });
    expect(screen.queryByRole('button', { name: t.agentStatusCancelTurn })).toBeNull();
    fireEvent.change(await screen.findByLabelText(t.agentComposerLabel), {
      target: { value: 'do it' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.agentSend }));
    fireEvent.click(await screen.findByRole('button', { name: t.agentStatusCancelTurn }));
    await waitFor(() => expect(cancelChatRun).toHaveBeenCalledWith('chat_1', 'run_7'));
    expect(api.stopAgentSession).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: t.agentStatusStop })).toBeInTheDocument();
  });

  it('looks up the run of a turn this tab did not start before cancelling it', async () => {
    const cancelChatRun = vi.fn().mockResolvedValue({ ok: true });
    const activeChatRuns = vi.fn().mockResolvedValue({
      data: [
        { chat_id: 'chat_other', run_id: 'run_x', status: 'running', kind: 'agent' },
        { chat_id: 'chat_1', run_id: 'run_9', status: 'running', kind: 'agent' },
      ],
    });
    const api = makeApi(content(boundSettings), {
      cancelChatRun,
      activeChatRuns,
    } as unknown as Partial<AgentChatApi>);
    renderView(api);
    const es = await attached();
    es.emit('snapshot', {
      state: 'prompting',
      pending: [],
      status: 'running',
      live: { updates: [] },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.agentStatusCancelTurn }));
    await waitFor(() => expect(cancelChatRun).toHaveBeenCalledWith('chat_1', 'run_9'));
  });

  it('tells the user when a turn has no portal run to cancel', async () => {
    const cancelChatRun = vi.fn().mockResolvedValue({ ok: true });
    const activeChatRuns = vi.fn().mockResolvedValue({ data: [] });
    const api = makeApi(content(boundSettings), {
      cancelChatRun,
      activeChatRuns,
    } as unknown as Partial<AgentChatApi>);
    const { onNotice } = renderView(api);
    const es = await attached();
    es.emit('snapshot', {
      state: 'prompting',
      pending: [],
      status: 'running',
      live: { updates: [] },
    });
    fireEvent.click(await screen.findByRole('button', { name: t.agentStatusCancelTurn }));
    await waitFor(() => expect(onNotice).toHaveBeenCalledWith(t.agentTurnNotCancelable));
    expect(cancelChatRun).not.toHaveBeenCalled();
  });

  it('renders agent text as Markdown, without raw HTML', async () => {
    const doc = content(boundSettings, [
      { id: 'u1', role: 'user', turn_id: 'u1', content: 'explain' },
      {
        id: 'u1_0',
        role: 'assistant',
        turn_id: 'u1',
        content: 'Use **bold** and `npm test`.\n\n<img src="x" data-testid="raw-img">',
        status: 'complete',
        stop_reason: 'end_turn',
      },
    ]);
    renderView(makeApi(doc));
    const strong = await screen.findByText('bold');
    expect(strong.tagName).toBe('STRONG');
    expect(screen.getByText('npm test').tagName).toBe('CODE');
    expect(screen.queryByTestId('raw-img')).toBeNull();
    expect(document.querySelector('[data-testid="agent-assistant-message"] img')).toBeNull();
  });

  it('shows the interrupted marker of a turn a restart cut off', async () => {
    const doc = content(boundSettings, [
      { id: 'u1', role: 'user', turn_id: 'u1', content: 'go' },
      {
        id: 'u1_0',
        role: 'assistant',
        turn_id: 'u1',
        content: 'x',
        status: 'interrupted',
        stop_reason: 'interrupted',
      },
    ]);
    renderView(makeApi(doc));
    expect(await screen.findByTestId('agent-stop-reason')).toHaveTextContent(
      t.agentStopInterrupted,
    );
  });

  it('badges a user message from an external ACP client', async () => {
    const doc = content(boundSettings, [
      { id: 'u1', role: 'user', turn_id: 'u1', content: 'from editor', origin: 'acp' },
    ]);
    renderView(makeApi(doc));
    expect(await screen.findByTestId('agent-origin-badge')).toHaveTextContent(t.agentViaAcp);
  });

  it('stops the session through the session API', async () => {
    const api = makeApi(content(boundSettings));
    renderView(api);
    const es = await attached();
    es.emit('snapshot', { state: 'ready', pending: [] });
    fireEvent.click(await screen.findByRole('button', { name: t.agentStatusStop }));
    await waitFor(() => expect(api.stopAgentSession).toHaveBeenCalledWith('ags_1'));
  });

  it('shows the ended banner and starts a new session with the next message', async () => {
    const api = makeApi(
      content(boundSettings, [{ id: 'u1', role: 'user', turn_id: 'u1', content: 'hi' }]),
    );
    renderView(api);
    const es = await attached();
    es.emit('snapshot', { state: 'ended', end_reason: 'idle', pending: [] });
    es.emit('done', { status: 'ended', end_reason: 'idle' });
    const banner = await screen.findByTestId('agent-ended-banner');
    // The hint is its own sentence after the end reason.
    expect(banner.querySelector('.MuiAlert-message')?.textContent).toBe(
      `${t.agentEndedBanner}: ${t.agentEndReasonIdle}. ${t.agentEndedResumeHint}`,
    );
    // No composer until the user asks for a new session.
    expect(screen.queryByLabelText(t.agentComposerLabel)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: t.agentNewSession }));
    fireEvent.change(await screen.findByLabelText(t.agentComposerLabel), {
      target: { value: 'again' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.agentSend }));
    await waitFor(() =>
      expect(api.startAgentChatRun).toHaveBeenCalledWith(
        'chat_1',
        expect.objectContaining({ user_message: 'again', new_session: true }),
      ),
    );
  });

  it('shows the divider a new session leaves in the chat', async () => {
    const doc = content(boundSettings, [
      { id: 'd', role: 'assistant', content: '', agent_session_divider: 'ags_2' },
    ]);
    renderView(makeApi(doc));
    expect(await screen.findByTestId('agent-divider')).toBeInTheDocument();
  });

  it.each([
    ['state', () => t.agentSessionDividerState],
    ['transcript', () => t.agentSessionDividerTranscript],
    ['none', () => t.agentSessionDividerNone],
    [undefined, () => t.agentSessionDivider],
  ])('words the divider for resume mode %s', async (mode, text) => {
    const doc = content(boundSettings, [
      {
        id: 'd',
        role: 'assistant',
        content: '',
        agent_session_divider: 'ags_2',
        ...(mode ? { agent_resume: mode } : {}),
      },
    ]);
    renderView(makeApi(doc));
    expect((await screen.findByTestId('agent-divider')).textContent).toBe(text());
  });

  it('reattaches after the stream was closed by the server', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      renderView(makeApi(content(boundSettings)));
      const es = await attached();
      es.readyState = FakeEventSource.CLOSED;
      act(() => es.onerror?.());
      await act(async () => {
        await vi.advanceTimersByTimeAsync(3100);
      });
      expect(FakeEventSource.instances).toHaveLength(2);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe('agent start panel', () => {
  const template = {
    id: 'agt_1',
    slug: 'codex',
    name: 'Codex',
    repo_url: 'https://git.example/r.git',
    repo_ref: 'main',
    repo_user_editable: false,
  };
  const token = (over: Partial<PortalToken>) =>
    ({
      id: 'tok_1',
      name: 'Parent',
      status: 'active',
      agent_access: 'selected',
      agent_template_ids: ['agt_1'],
      vault_entry_ids: ['vlt_1'],
      ...over,
    }) as PortalToken;

  beforeEach(() => vi.stubGlobal('EventSource', FakeEventSource));
  afterEach(() => vi.unstubAllGlobals());

  it('lists only tokens with agent access to the template', () => {
    const list = agentParentTokens(
      [
        token({}),
        token({ id: 'b', agent_access: 'none' }),
        token({ id: 'c', agent_template_ids: ['other'] }),
        token({ id: 'd', agent_access: 'all', agent_template_ids: [] }),
        token({ id: 'e', status: 'disabled' }),
      ],
      'agt_1',
    );
    expect(list.map((x) => x.id)).toEqual(['tok_1', 'd']);
  });

  it('helps with the parent token: the refusal first, then a missing token, else the help', () => {
    expect(parentTokenHelp(t, true, 0)).toBe(t.agentStartTokenRequired);
    expect(parentTokenHelp(t, true, 2)).toBe(t.agentStartTokenRequired);
    expect(parentTokenHelp(t, false, 0)).toBe(t.agentStartNoToken);
    expect(parentTokenHelp(t, false, 2)).toBe(t.agentStartParentTokenHelp);
  });

  it('refuses to start without a parent token, then starts with token, repo and vault', async () => {
    const api = makeApi(content({ agent_template_id: 'agt_1' }));
    const { onStarting } = renderView(api, {
      template,
      tokens: [token({})],
      loadVaultEntries: () =>
        Promise.resolve([{ id: 'vlt_1', name: 'gh', kind: 'git', shared: false }]),
    });
    await screen.findByTestId('agent-start-panel');
    // The repo is locked by the template.
    expect(screen.getByLabelText(t.agentStartRepoUrl)).toBeDisabled();
    fireEvent.change(screen.getByLabelText(t.agentStartPromptLabel), {
      target: { value: 'fix it' },
    });
    fireEvent.click(screen.getByRole('button', { name: t.agentStartButton }));
    expect(screen.getByText(t.agentStartTokenRequired)).toBeInTheDocument();
    expect(api.startAgentChatRun).not.toHaveBeenCalled();
    expect(onStarting).not.toHaveBeenCalled();

    fireEvent.mouseDown(screen.getByLabelText(new RegExp(t.agentStartParentToken)));
    fireEvent.click(await screen.findByRole('option', { name: 'Parent' }));
    // The token's vault selection is preselected.
    await waitFor(() => expect(screen.getByLabelText(/gh/)).toBeChecked());
    fireEvent.click(screen.getByRole('button', { name: t.agentStartButton }));
    await waitFor(() =>
      expect(api.startAgentChatRun).toHaveBeenCalledWith('chat_1', {
        user_message: 'fix it',
        settings: {
          agent_template_id: 'agt_1',
          run_as_token_id: 'tok_1',
          repo: { url: 'https://git.example/r.git', ref: 'main' },
          vault_entry_ids: ['vlt_1'],
        },
      }),
    );
    expect(onStarting).toHaveBeenCalledWith('chat_1', 'agt_1', 'fix it');
  });

  it('starts with the picked model in the run settings', async () => {
    const api = makeApi(content({ agent_template_id: 'agt_1' }));
    renderView(api, {
      template,
      tokens: [token({})],
      fetchModels: () =>
        Promise.resolve([{ id: 'gpt-a', display_name: 'gpt-a', flavors: ['openai'] } as never]),
    });
    await screen.findByTestId('agent-start-panel');
    fireEvent.change(screen.getByLabelText(t.agentStartPromptLabel), { target: { value: 'go' } });
    fireEvent.mouseDown(screen.getByLabelText(new RegExp(t.agentStartParentToken)));
    fireEvent.click(await screen.findByRole('option', { name: 'Parent' }));
    await waitFor(() => expect(screen.getByLabelText(new RegExp(t.agentStartModel))).toBeEnabled());
    fireEvent.mouseDown(screen.getByLabelText(new RegExp(t.agentStartModel)));
    fireEvent.click(await screen.findByRole('option', { name: 'gpt-a' }));
    fireEvent.click(screen.getByRole('button', { name: t.agentStartButton }));
    await waitFor(() =>
      expect(api.startAgentChatRun).toHaveBeenCalledWith(
        'chat_1',
        expect.objectContaining({
          settings: expect.objectContaining({ model: 'gpt-a', run_as_token_id: 'tok_1' }),
        }),
      ),
    );
  });

  it('reports a failed start so the chat is no agent chat after all', async () => {
    const api = makeApi(content({ agent_template_id: 'agt_1' }), {
      startAgentChatRun: vi
        .fn()
        .mockRejectedValue(new PortalApiError(403, 'agents.access_none', 'no')),
    });
    const { onStarting, onStartFailed, onError } = renderView(api, {
      template,
      tokens: [token({})],
    });
    await screen.findByTestId('agent-start-panel');
    fireEvent.change(screen.getByLabelText(t.agentStartPromptLabel), { target: { value: 'go' } });
    fireEvent.mouseDown(screen.getByLabelText(new RegExp(t.agentStartParentToken)));
    fireEvent.click(await screen.findByRole('option', { name: 'Parent' }));
    fireEvent.click(screen.getByRole('button', { name: t.agentStartButton }));
    await waitFor(() => expect(onStartFailed).toHaveBeenCalledWith('chat_1'));
    expect(onStarting).toHaveBeenCalled();
    expect(onError).toHaveBeenCalled();
  });
});
