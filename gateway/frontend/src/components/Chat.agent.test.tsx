// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Chat } from './Chat';
import { ChatStoreProvider } from './chat/ChatStore';
import { ToastProvider } from './shared/ToastProvider';
import { messages } from '../i18n';
import type { PortalToken } from '../api';

const t = messages.en;

class FakeEventSource {
  static instances: FakeEventSource[] = [];
  static CLOSED = 2;
  readyState = 1;
  onerror: (() => void) | null = null;
  constructor(public url: string) {
    FakeEventSource.instances.push(this);
  }
  addEventListener() {}
  close() {}
}

const token = {
  id: 'tok_1',
  name: 'Parent',
  status: 'active',
  scopes: ['gateway:use'],
  agent_access: 'all',
  agent_template_ids: [],
  vault_entry_ids: [],
} as unknown as PortalToken;

function makeApi(
  rows: { id: string; title: string; content: unknown }[],
  activeRuns: unknown[] = [],
) {
  const stamp = '2026-12-20T10:00:00Z';
  return {
    chats: vi.fn(async () => ({
      data: rows.map((r) => ({ id: r.id, title: r.title, created_at: stamp, updated_at: stamp })),
      max_content_bytes: 1 << 20,
    })),
    createChat: vi.fn(async () => {
      const row = { id: 'chat_new', title: '', content: { settings: {}, messages: [] } };
      rows.unshift(row);
      return { ...row, created_at: stamp, updated_at: stamp };
    }),
    chat: vi.fn(async (id: string) => ({
      ...rows.find((r) => r.id === id)!,
      created_at: stamp,
      updated_at: stamp,
    })),
    saveChat: vi.fn(async (id: string, body: { title: string }) => ({
      id,
      title: body.title,
      updated_at: stamp,
    })),
    saveChatKeepalive: vi.fn(),
    deleteChat: vi.fn(async () => ({ ok: true })),
    startChatRun: vi.fn(),
    cancelChatRun: vi.fn(),
    activeChatRuns: vi.fn(async () => ({ data: activeRuns })),
    deleteMessageAudio: vi.fn(),
    pruneChatAudio: vi.fn(),
    serverModels: vi.fn(async () => []),
    modelImageOptions: vi.fn(async () => ({})),
    modelVoices: vi.fn(async () => []),
    modelSpeechLanguage: vi.fn(),
    modelSpeechStreaming: vi.fn(),
    modelTranscriptionStreaming: vi.fn(),
    createLiveTranscriptionTicket: vi.fn(),
    createVoiceChatTicket: vi.fn(),
    synthVoiceSection: vi.fn(),
    startAgentChatRun: vi.fn(async () => ({ run_id: 'r', chat_id: 'x', status: 'running' })),
    postAgentDecisions: vi.fn(),
    stopAgentSession: vi.fn(),
    setAgentSessionConfig: vi.fn(),
    usableAgentTemplates: vi.fn(async () => [
      { id: 'agt_1', slug: 'codex', name: 'Codex', repo_url: 'https://g/r.git', repo_ref: 'main' },
    ]),
    myVaultEntries: vi.fn(async () => []),
  };
}

function renderChat(api: ReturnType<typeof makeApi>) {
  render(
    <ToastProvider>
      <ChatStoreProvider
        api={api as unknown as React.ComponentProps<typeof ChatStoreProvider>['api']}
        models={[]}
        tokens={[token]}
        onRefresh={async () => {}}
        t={t}
        locale="en"
      >
        <Chat t={t} />
      </ChatStoreProvider>
    </ToastProvider>,
  );
}

describe('Chat agent mode', () => {
  beforeEach(() => {
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);
    vi.stubGlobal('localStorage', {
      getItem: () => null,
      setItem: () => {},
      removeItem: () => {},
      clear: () => {},
      key: () => null,
      length: 0,
    });
  });
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it('offers an Agents tab in an empty chat and opens the start panel for a template', async () => {
    renderChat(
      makeApi([{ id: 'chat_1', title: 'Empty', content: { settings: {}, messages: [] } }]),
    );
    fireEvent.click(await screen.findByRole('button', { name: t.chatPickerAgents }));
    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.agentPickerLabel }));
    fireEvent.click(await screen.findByRole('option', { name: 'Codex' }));
    expect(await screen.findByTestId('agent-start-panel')).toBeInTheDocument();
    // The model controls are gone in agent mode.
    // (the start panel's own model select carries the same label, so it is left out)
    const panel = screen.getByTestId('agent-start-panel');
    expect(
      screen.queryAllByRole('combobox', { name: t.chatModel }).filter((el) => !panel.contains(el)),
    ).toEqual([]);
  });

  it('opens an agent chat in agent mode, attached to its event stream, and never saves it', async () => {
    const api = makeApi(
      [
        {
          id: 'chat_1',
          title: 'Agent',
          content: {
            settings: {
              agent_template_id: 'agt_1',
              agent_session_id: 'ags_1',
              run_as_token_id: 'tok_1',
            },
            messages: [{ id: 'u1', role: 'user', turn_id: 'u1', content: 'hello agent' }],
          },
        },
      ],
      // The agent's portal run is no text run: it must not be subscribed as one.
      [{ chat_id: 'chat_1', run_id: 'run_1', status: 'running', kind: 'agent' }],
    );
    renderChat(api);
    expect(await screen.findByText('hello agent')).toBeInTheDocument();
    await waitFor(() =>
      expect(FakeEventSource.instances.map((e) => e.url)).toEqual([
        '/api/portal/chats/chat_1/events',
      ]),
    );
    expect(api.saveChat).not.toHaveBeenCalled();
    expect(api.saveChatKeepalive).not.toHaveBeenCalled();
  });

  it('does not carry a typed draft from one agent chat into another', async () => {
    const bound = (id: string) => ({
      id,
      title: id === 'chat_1' ? 'First' : 'Second',
      content: {
        settings: {
          agent_template_id: 'agt_1',
          agent_session_id: `ags_${id}`,
          run_as_token_id: 'tok_1',
        },
        messages: [{ id: 'u1', role: 'user', turn_id: 'u1', content: `hi ${id}` }],
      },
    });
    renderChat(makeApi([bound('chat_1'), bound('chat_2')]));
    // The newest listed chat opens first; type a draft there.
    const composer = await screen.findByLabelText(t.agentComposerLabel);
    fireEvent.change(composer, { target: { value: 'secret draft' } });
    expect((composer as HTMLTextAreaElement).value).toBe('secret draft');
    const otherTitle = screen.queryByText('hi chat_1') ? 'Second' : 'First';
    fireEvent.click(screen.getByRole('button', { name: otherTitle }));
    await waitFor(() =>
      expect((screen.getByLabelText(t.agentComposerLabel) as HTMLTextAreaElement).value).toBe(''),
    );
  });
});
