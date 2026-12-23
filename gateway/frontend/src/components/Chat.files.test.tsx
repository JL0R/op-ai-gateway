// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Chat } from './Chat';
import { ChatStoreProvider } from './chat/ChatStore';
import { ToastProvider } from './shared/ToastProvider';
import { makeFilesApi } from './files/testApi';
import { messages } from '../i18n';
import type { PortalToken } from '../api';

const t = messages.en;
const stamp = '2026-12-24T10:00:00Z';

class FakeEventSource {
  readyState = 1;
  addEventListener() {}
  close() {}
}

const token = { id: 'tok_1', name: 'Parent', status: 'active', scopes: ['gateway:use'] };

function chatApi() {
  const row = { id: 'chat_1', title: 'T', content: { settings: {}, messages: [] } };
  return {
    chats: vi.fn(async () => ({
      data: [{ id: 'chat_1', title: 'T', created_at: stamp, updated_at: stamp }],
      max_content_bytes: 1 << 20,
    })),
    createChat: vi.fn(),
    chat: vi.fn(async () => ({ ...row, created_at: stamp, updated_at: stamp })),
    saveChat: vi.fn(async () => ({ id: 'chat_1', title: 'T', updated_at: stamp })),
    saveChatKeepalive: vi.fn(),
    deleteChat: vi.fn(),
    activeChatRuns: vi.fn(async () => ({ data: [] })),
    serverModels: vi.fn(async () => []),
    modelImageOptions: vi.fn(async () => ({})),
    modelVoices: vi.fn(async () => []),
  };
}

function renderChat(filesApi?: ReturnType<typeof makeFilesApi>) {
  render(
    <ToastProvider>
      <ChatStoreProvider
        api={chatApi() as unknown as React.ComponentProps<typeof ChatStoreProvider>['api']}
        models={[]}
        tokens={[token as unknown as PortalToken]}
        onRefresh={async () => {}}
        t={t}
        locale="en"
      >
        <Chat t={t} filesApi={filesApi} />
      </ChatStoreProvider>
    </ToastProvider>,
  );
}

describe('Chat file panel', () => {
  beforeEach(() => {
    vi.stubGlobal('EventSource', FakeEventSource);
    const store = new Map<string, string>();
    vi.stubGlobal('localStorage', {
      getItem: (k: string) => store.get(k) ?? null,
      setItem: (k: string, v: string) => store.set(k, v),
      removeItem: (k: string) => store.delete(k),
      clear: () => store.clear(),
      key: () => null,
      length: 0,
    });
  });
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it('is hidden while files is off', async () => {
    renderChat(undefined);
    await screen.findByRole('button', { name: t.chatSettings });
    expect(screen.queryByRole('button', { name: t.filesPanelToggle })).toBeNull();
  });

  it('opens from the toggle and remembers the state', async () => {
    const api = makeFilesApi();
    renderChat(api);
    fireEvent.click(await screen.findByRole('button', { name: t.filesPanelToggle }));
    expect(await screen.findByRole('button', { name: '/me' })).toBeInTheDocument();
    await waitFor(() => expect(localStorage.getItem('op.chat.filesPanelOpen')).toBe('1'));
    fireEvent.click(screen.getByRole('button', { name: t.filesPanelToggle }));
    expect(screen.queryByRole('button', { name: '/me' })).toBeNull();
    expect(localStorage.getItem('op.chat.filesPanelOpen')).toBe('0');
  });

  it('puts an attached text file into the composer', async () => {
    renderChat(makeFilesApi());
    fireEvent.click(await screen.findByRole('button', { name: t.filesPanelToggle }));
    fireEvent.click(await screen.findByRole('button', { name: '/me' }));
    fireEvent.click(await screen.findByRole('button', { name: 'a.md' }));
    fireEvent.click(await screen.findByRole('button', { name: t.filesPanelAttach }));
    expect(
      await screen.findByDisplayValue(/^File \/me\/a\.md \(version v1\):/),
    ).toBeInTheDocument();
  });
});
