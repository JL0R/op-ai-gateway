// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from 'vitest';
import { Chat } from './Chat';
import { ChatStoreProvider } from './chat/ChatStore';
import { SUGGEST_MODEL_STORAGE_KEY } from './chat/suggest/suggestModels';
import { ToastProvider } from './shared/ToastProvider';
import { messages } from '../i18n';
import {
  NO_SPEECH_LANGUAGE,
  NO_SPEECH_STREAMING,
  chatSuggestApi,
  PortalApiError,
  type ModelOption,
  type PortalToken,
  type StartChatRunBody,
} from '../api';
import { formatPortalError } from './shared/format';

const t = messages.en;

class FakeEventSource {
  static CLOSED = 2;
  readyState = 1;
  onerror: (() => void) | null = null;
  constructor(public url: string) {}
  addEventListener() {}
  close() {}
}

const models: ModelOption[] = [
  {
    id: 'chat-a',
    display_name: 'Chat A',
    flavors: ['openai'],
    loading_on_count: 0,
    local: true,
    role: 'chat',
    loaded: true,
    loaded_on: ['srv-1'],
  },
  {
    id: 'fim-b',
    display_name: 'Fim B',
    flavors: ['openai'],
    loading_on_count: 0,
    local: true,
    role: 'chat',
    fim: true,
    loaded: true,
  },
  {
    id: 'cold-c',
    display_name: 'Cold C',
    flavors: ['openai'],
    loading_on_count: 0,
    local: true,
    role: 'chat',
    loaded: false,
  },
  {
    id: 'vendor-d',
    display_name: 'Vendor D',
    flavors: ['openai'],
    loading_on_count: 0,
    local: false,
    role: 'chat',
    loaded: true,
  },
  {
    id: 'group-e',
    display_name: 'Group E',
    flavors: ['openai'],
    loading_on_count: 0,
    local: true,
    role: 'chat',
    is_group: true,
  },
  {
    id: 'speech-f',
    display_name: 'Speech F',
    flavors: ['openai'],
    loading_on_count: 0,
    local: true,
    role: 'speech',
    speech: true,
  },
  {
    id: 'image-g',
    display_name: 'Image G',
    flavors: ['openai'],
    loading_on_count: 0,
    local: true,
    role: 'image',
    image: true,
  },
];

const token = {
  id: 'tok_1',
  name: 'Runner',
  secret_prefix: 'dev-secr',
  status: 'active',
  scopes: ['gateway:use'],
  expires_at: null,
  last_used_at: null,
  created_at: '2026-07-10T12:00:00Z',
  model_override: '',
  log_communication: false,
  secret: false,
  claude_code_usage_display: false,
  send_usage_limits: false,
  codex_model_switch_prompt: false,
  is_chat_session: false,
  deletable: true,
} as unknown as PortalToken;

type Row = { id: string; title: string; content: unknown };

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function makeApi(rows: Row[], fetcher: Mock) {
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
    startChatRun: vi.fn(async (chatId: string, _body: StartChatRunBody) => ({
      run_id: 'run_1',
      chat_id: chatId,
      status: 'running' as const,
    })),
    cancelChatRun: vi.fn(async () => ({ ok: true })),
    activeChatRuns: vi.fn(async () => ({ data: [] })),
    deleteMessageAudio: vi.fn(),
    pruneChatAudio: vi.fn(),
    serverModels: vi.fn(async () => []),
    modelImageOptions: vi.fn(async () => ({})),
    modelVoices: vi.fn(async () => []),
    modelSpeechLanguage: vi.fn(async () => NO_SPEECH_LANGUAGE),
    modelSpeechStreaming: vi.fn(async () => NO_SPEECH_STREAMING),
    modelTranscriptionStreaming: vi.fn(async () => false),
    createLiveTranscriptionTicket: vi.fn(),
    createVoiceChatTicket: vi.fn(),
    synthVoiceSection: vi.fn(),
    // The real client over a recording fetcher: the endpoint, body and headers are what
    // the portal would send.
    chatSuggest: chatSuggestApi(fetcher).suggest,
  };
}

function seededRow(settings: Record<string, unknown> = {}, msgs: unknown[] = []): Row {
  return {
    id: 'chat_1',
    title: 'Seeded',
    content: { settings: { model: 'chat-a', ...settings }, messages: msgs },
  };
}

let storage: Map<string, string>;
let fetcher: Mock;

function renderChat(rows: Row[] = [seededRow()]) {
  const api = makeApi(rows, fetcher);
  const view = render(
    <ToastProvider>
      <ChatStoreProvider
        api={api as unknown as React.ComponentProps<typeof ChatStoreProvider>['api']}
        models={models}
        tokens={[token]}
        onRefresh={async () => {}}
        t={t}
        locale="en"
      >
        <Chat t={t} />
      </ChatStoreProvider>
    </ToastProvider>,
  );
  return { api, view };
}

async function pickOption(comboLabel: string, optionText: string) {
  fireEvent.mouseDown(screen.getByRole('combobox', { name: comboLabel }));
  fireEvent.click(await screen.findByRole('option', { name: optionText }));
}

function composer() {
  // By id: an image or speech thread labels the same field differently.
  const el = document.getElementById('chat-message');
  if (!(el instanceof HTMLTextAreaElement)) throw new Error('composer not rendered');
  return el;
}

function suggestPicker() {
  return screen.getByRole('combobox', { name: t.chatSuggestModel }) as HTMLInputElement;
}

// A positive wait spans the 300 ms pause plus the request under CI load.
const SLOW = { timeout: 5000 };

// Longer than the 300 ms pause: a request that was going to be sent has been by now.
const pastThePause = () => act(() => new Promise((r) => setTimeout(r, 500)));

function mirrorText() {
  return document.querySelector('[data-ghost-mirror]')?.textContent ?? '';
}

// Types into the focused composer the way a browser does: the value changes and the caret
// sits after the last character (or where `caret` says).
function type(value: string, caret = value.length) {
  const el = composer();
  act(() => el.focus());
  fireEvent.change(el, { target: { value } });
  el.setSelectionRange(caret, caret);
  fireEvent.select(el);
}

beforeEach(() => {
  vi.stubGlobal('EventSource', FakeEventSource);
  storage = new Map();
  vi.stubGlobal('localStorage', {
    getItem: (k: string) => (storage.has(k) ? storage.get(k)! : null),
    setItem: (k: string, v: string) => storage.set(k, String(v)),
    removeItem: (k: string) => storage.delete(k),
    clear: () => storage.clear(),
    key: () => null,
    get length() {
      return storage.size;
    },
  });
  fetcher = vi.fn(async () => jsonResponse({ suggestion: ' world' }));
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe('Chat prompt suggestions', () => {
  it('shows the suggestion picker only for text threads', async () => {
    renderChat();
    expect(await screen.findByRole('combobox', { name: t.chatSuggestModel })).toBeInTheDocument();
    await pickOption(t.chatModel, 'Image G');
    await waitFor(() =>
      expect(screen.queryByRole('combobox', { name: t.chatSuggestModel })).toBeNull(),
    );
  });

  it('lists only eligible models, FIM ones marked, not-loaded ones marked', async () => {
    renderChat();
    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.chatSuggestModel }));
    const listbox = await screen.findByRole('listbox');
    const names = within(listbox)
      .getAllByRole('option')
      .map((o) => o.textContent);
    expect(names).toEqual([
      t.chatSuggestOff,
      'Chat A',
      `Fim B (${t.chatSuggestFimMark})`,
      'Cold C',
    ]);
    // The loaded dot, as in the chat model picker: present on a loaded model, absent on a
    // model that is not loaded.
    const dot = (name: string) =>
      screen.getByRole('option', { name }).querySelector('span[aria-hidden][title]');
    expect(dot('Chat A')).toHaveAttribute('title', `${t.chatModelLoadedOn}: srv-1`);
    expect(dot(`Fim B (${t.chatSuggestFimMark})`)).toHaveAttribute('title', t.chatModelLoaded);
    expect(dot('Cold C')).toBeNull();
  });

  it('persists the choice in localStorage', async () => {
    const { view } = renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    expect(suggestPicker().value).toBe(t.chatSuggestOff);
    await pickOption(t.chatSuggestModel, 'Chat A');
    expect(storage.get(SUGGEST_MODEL_STORAGE_KEY)).toBe('chat-a');
    view.unmount();
    renderChat();
    await waitFor(() => expect(suggestPicker().value).toBe('Chat A'));
    await pickOption(t.chatSuggestModel, t.chatSuggestOff);
    expect(storage.has(SUGGEST_MODEL_STORAGE_KEY)).toBe(false);
  });

  it('a stored model missing from the listing reads as off with the gone hint', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'gone-model');
    renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    expect(suggestPicker().value).toBe(t.chatSuggestOff);
    expect(screen.getByText(t.chatSuggestModelGone)).toBeInTheDocument();
    expect(storage.get(SUGGEST_MODEL_STORAGE_KEY)).toBe('gone-model');
    type('Hello');
    await pastThePause();
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('a chosen model that is not loaded says so and asks nothing', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'cold-c');
    renderChat();
    expect(await screen.findByText(t.chatSuggestNotLoaded)).toBeInTheDocument();
    type('Hello');
    await pastThePause();
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('typing shows ghost text from the endpoint and Tab accepts it', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'chat-a');
    renderChat([
      seededRow({}, [
        { id: 'u1', role: 'user', turn_id: 'u1', content: 'first question' },
        { id: 'a1', role: 'assistant', turn_id: 'u1', content: 'first answer' },
      ]),
    ]);
    await screen.findByText('first answer');
    type('Hello');
    await waitFor(() => expect(mirrorText()).toBe('Hello world'), SLOW);
    expect(composer().value).toBe('Hello');
    const [url, init] = fetcher.mock.calls[0];
    expect(url).toBe('/api/portal/chat-suggest');
    expect(JSON.parse(init.body)).toEqual({
      model: 'chat-a',
      prefix: 'Hello',
      suffix: '',
      history: [
        { role: 'user', text: 'first question' },
        { role: 'assistant', text: 'first answer' },
      ],
    });
    // No run-as token: no header, and never the thread's server override.
    expect(init.headers['X-OP-Run-As-Token']).toBeUndefined();
    expect(JSON.parse(init.body).server_override).toBeUndefined();

    expect(fireEvent.keyDown(composer(), { key: 'Tab' })).toBe(false);
    expect(composer().value).toBe('Hello world');
    expect(mirrorText()).toBe('');
  });

  it('Enter sends only the typed text while a suggestion shows', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'chat-a');
    const { api } = renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    type('Hello');
    await waitFor(() => expect(mirrorText()).toBe('Hello world'), SLOW);
    fireEvent.keyDown(composer(), { key: 'Enter' });
    await waitFor(() => expect(api.startChatRun).toHaveBeenCalled());
    const body = api.startChatRun.mock.calls[0][1];
    expect(JSON.stringify(body.user_message)).toContain('"Hello"');
    expect(JSON.stringify(body.user_message)).not.toContain('world');
    expect(mirrorText()).toBe('');
  });

  it('sends the run-as token header when the thread runs as a token', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'chat-a');
    renderChat([seededRow({ run_as_token_id: 'tok_1' })]);
    await waitFor(() =>
      expect(
        (screen.getByRole('combobox', { name: t.chatRunAsTokenLabel }) as HTMLInputElement).value,
      ).toBe('Runner'),
    );
    type('Hello');
    await waitFor(() => expect(fetcher).toHaveBeenCalled(), SLOW);
    const [, init] = fetcher.mock.calls[0];
    expect(init.headers['X-OP-Run-As-Token']).toBe('tok_1');
  });

  it('asks only while the caret is at the end of the draft', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'chat-a');
    renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    // Caret in the middle of the draft: a suggestion would be drawn over the tail.
    type('Hello there', 5);
    await pastThePause();
    expect(fetcher).not.toHaveBeenCalled();
    // Only whitespace after the caret counts as the end.
    type('Hello  \n', 5);
    await waitFor(() => expect(fetcher).toHaveBeenCalledTimes(1), SLOW);
    expect(JSON.parse(fetcher.mock.calls[0][1].body)).toMatchObject({
      prefix: 'Hello',
      suffix: '  \n',
    });
  });

  it('asks nothing once the composer lost the focus', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'chat-a');
    renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    type('Hello');
    act(() => composer().blur());
    await pastThePause();
    expect(fetcher).not.toHaveBeenCalled();
  });

  it('a 401 from the endpoint is a suggestion failure, not a session expiry', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'chat-a');
    fetcher.mockImplementation(async () =>
      jsonResponse({ error: { code: 'upstream.unauthorized', message: 'bad key' } }, 401),
    );
    renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    type('Hello');
    const shown = t.chatSuggestError(
      formatPortalError(new PortalApiError(401, 'upstream.unauthorized', 'bad key'), t),
    );
    expect(await screen.findByText(shown, undefined, SLOW)).toBeInTheDocument();
    // The chat stays usable: the composer is still there and holds the draft.
    expect(composer().value).toBe('Hello');
  });

  it('localises the error hint like every portal error', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'chat-a');
    fetcher.mockImplementation(async () =>
      jsonResponse(
        { error: { code: 'portal.chat_suggest_unavailable', message: 'raw english' } },
        400,
      ),
    );
    renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    type('Hello');
    expect(
      await screen.findByText(
        t.chatSuggestError(`portal.chat_suggest_unavailable: ${t.errorChatSuggestUnavailable}`),
        undefined,
        SLOW,
      ),
    ).toBeInTheDocument();
    expect(screen.queryByText(/raw english/)).toBeNull();
  });

  it('keeps the not-ready and error hints when the composer loses the focus', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'chat-a');
    fetcher.mockImplementation(async () =>
      jsonResponse({ error: { code: 'portal.chat_suggest_not_ready', message: 'nope' } }, 409),
    );
    const { view } = renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    type('Hello');
    expect(await screen.findByText(t.chatSuggestNotLoaded, undefined, SLOW)).toBeInTheDocument();
    act(() => composer().blur());
    expect(screen.getByText(t.chatSuggestNotLoaded)).toBeInTheDocument();
    view.unmount();

    fetcher.mockImplementation(async () =>
      jsonResponse({ error: { code: 'upstream.unauthorized', message: 'bad key' } }, 401),
    );
    renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    type('Hello');
    const shown = t.chatSuggestError(
      formatPortalError(new PortalApiError(401, 'upstream.unauthorized', 'bad key'), t),
    );
    expect(await screen.findByText(shown, undefined, SLOW)).toBeInTheDocument();
    act(() => composer().blur());
    expect(screen.getByText(shown)).toBeInTheDocument();
  });

  it('asks once for the draft when the composer gets the focus back', async () => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'chat-a');
    renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    type('Hello');
    act(() => composer().blur());
    await pastThePause();
    expect(fetcher).not.toHaveBeenCalled();
    act(() => composer().focus());
    await waitFor(() => expect(fetcher).toHaveBeenCalledTimes(1), SLOW);
    expect(JSON.parse(fetcher.mock.calls[0][1].body)).toMatchObject({ prefix: 'Hello' });
    await waitFor(() => expect(mirrorText()).toBe('Hello world'), SLOW);
    await pastThePause();
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it.each([
    ['an image', 'Image G'],
    ['a speech', 'Speech F'],
  ])('%s thread sends no suggest request', async (_kind, modelName) => {
    storage.set(SUGGEST_MODEL_STORAGE_KEY, 'chat-a');
    renderChat();
    await screen.findByRole('combobox', { name: t.chatSuggestModel });
    await pickOption(t.chatModel, modelName);
    await waitFor(() =>
      expect(screen.queryByRole('combobox', { name: t.chatSuggestModel })).toBeNull(),
    );
    type('Hello');
    await pastThePause();
    expect(fetcher).not.toHaveBeenCalled();
  });
});
