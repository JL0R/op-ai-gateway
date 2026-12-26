// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Project chats in the store: the base of a shared chat's save, the reload on chat.stale, the
// read-along poll of a chat the caller cannot write, and the closed composer of such a chat.

import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Chat } from '../Chat';
import { ChatStoreProvider, READ_ALONG_POLL_MS, useChatStore } from './ChatStore';
import { ToastProvider } from '../shared/ToastProvider';
import { PortalApiError } from '../../api/transport';
import { messages, type Locale } from '../../i18n';
import {
  NO_SPEECH_LANGUAGE,
  NO_SPEECH_STREAMING,
  type ActiveChatRun,
  type ChatSummary,
  type FileProject,
  type ModelOption,
} from '../../api';

const models: ModelOption[] = [
  { id: 'gpt-oss-20b', display_name: 'gpt-oss-20b', flavors: ['openai'], loading_on_count: 0 },
];

class FakeEventSource {
  static instances: FakeEventSource[] = [];
  url: string;
  onerror: (() => void) | null = null;
  constructor(url: string) {
    this.url = url;
    FakeEventSource.instances.push(this);
  }
  addEventListener() {}
  close() {}
}

type Row = ChatSummary & { content: unknown };

function row(id: string, updatedAt: string, extra: Partial<ChatSummary> = {}): Row {
  return {
    id,
    title: id,
    created_at: updatedAt,
    updated_at: updatedAt,
    content: { settings: { model: 'gpt-oss-20b' }, messages: [] },
    ...extra,
  };
}

function makeApi(seed: Row[]) {
  const rows = [...seed];
  return {
    rows,
    chats: vi.fn(async () => ({
      data: rows.map(({ content: _content, ...rest }) => rest),
      max_content_bytes: 1,
    })),
    createChat: vi.fn(async () => row('new', '2026-12-24T00:00:00Z')),
    chat: vi.fn(async (id: string) => rows.find((r) => r.id === id)!),
    saveChat: vi.fn(
      async (id: string, body: { title: string; content?: unknown; base_updated_at?: string }) => {
        const found = rows.find((r) => r.id === id)!;
        return { ...found, title: body.title, updated_at: '2026-12-24T09:00:00.000000001Z' };
      },
    ),
    deleteChat: vi.fn(async () => ({ ok: true })),
    startChatRun: vi.fn(),
    cancelChatRun: vi.fn(),
    activeChatRuns: vi.fn(async () => ({ data: [] as ActiveChatRun[] })),
    deleteMessageAudio: vi.fn(),
    pruneChatAudio: vi.fn(),
    serverModels: vi.fn(async () => []),
    modelImageOptions: vi.fn(async () => ({})),
    modelVoices: vi.fn(async () => [] as string[]),
    modelSpeechStreaming: vi.fn(async () => NO_SPEECH_STREAMING),
    modelSpeechLanguage: vi.fn(async () => NO_SPEECH_LANGUAGE),
    modelTranscriptionStreaming: vi.fn(async () => false),
    createLiveTranscriptionTicket: vi.fn(),
    createVoiceChatTicket: vi.fn(),
    synthVoiceSection: vi.fn(),
    saveChatKeepalive: vi.fn(),
    listFileProjects: vi.fn(async (): Promise<FileProject[]> => [
      { id: 'fp_1', name: 'Apollo', role: 'writer', members: [] },
    ]),
  };
}

function Probe() {
  const c = useChatStore();
  return (
    <div>
      <span data-testid="active">{c.activeChatId ?? ''}</span>
      <span data-testid="can-write">{String(c.activeChatCanWrite)}</span>
      <span data-testid="input">{c.input}</span>
      <span data-testid="can-answer">{String(c.canAnswerApprovals)}</span>
      <span data-testid="projects">{c.fileProjects.map((p) => p.name).join('|')}</span>
      <button type="button" onClick={() => c.setInput('unsent draft')}>
        draft
      </button>
      <button type="button" onClick={() => void c.renameChat('p1', 'Renamed')}>
        rename-p1
      </button>
      <button type="button" onClick={() => c.selectChat('p1')}>
        select-p1
      </button>
      <button type="button" onClick={() => c.selectChat('p2')}>
        select-p2
      </button>
    </div>
  );
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function mount(api: ReturnType<typeof makeApi>, children: React.ReactNode, userId = 'usr_me') {
    return render(
      <ToastProvider>
        <ChatStoreProvider
          api={api}
          models={models}
          tokens={[]}
          onRefresh={vi.fn(async () => {})}
          t={t}
          locale={locale}
          userId={userId}
        >
          {children}
        </ChatStoreProvider>
      </ToastProvider>,
    );
  }

  beforeEach(() => {
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource);
  });
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  describe(`project chats in the store [${locale}]`, () => {
    it('loads the caller’s projects for the sidebar', async () => {
      const api = makeApi([row('p1', '2026-12-24T08:00:00Z')]);
      mount(api, <Probe />);
      expect(await screen.findByTestId('projects')).toHaveTextContent('Apollo');
    });

    it('names the loaded updated_at as the base of a shared chat’s save', async () => {
      const api = makeApi([
        row('p1', '2026-12-24T08:00:00.123456Z', {
          project_id: 'fp_1',
          shared: true,
          can_write: true,
        }),
      ]);
      mount(api, <Probe />);
      await waitFor(() => expect(screen.getByTestId('active')).toHaveTextContent('p1'));
      fireEvent.click(screen.getByText('rename-p1'));
      await waitFor(() => expect(api.saveChat).toHaveBeenCalledTimes(1));
      expect(api.saveChat).toHaveBeenCalledWith('p1', {
        title: 'Renamed',
        base_updated_at: '2026-12-24T08:00:00.123456Z',
      });
    });

    it('names no base for a personal chat', async () => {
      const api = makeApi([row('p1', '2026-12-24T08:00:00Z')]);
      mount(api, <Probe />);
      await waitFor(() => expect(screen.getByTestId('active')).toHaveTextContent('p1'));
      fireEvent.click(screen.getByText('rename-p1'));
      await waitFor(() => expect(api.saveChat).toHaveBeenCalledTimes(1));
      expect(api.saveChat).toHaveBeenCalledWith('p1', { title: 'Renamed' });
    });

    it('reloads on chat.stale and keeps the unsent composer text', async () => {
      const api = makeApi([
        row('p1', '2026-12-24T08:00:00Z', { project_id: 'fp_1', shared: true, can_write: true }),
      ]);
      mount(api, <Probe />);
      await waitFor(() => expect(screen.getByTestId('active')).toHaveTextContent('p1'));
      fireEvent.click(screen.getByText('draft'));
      expect(screen.getByTestId('input')).toHaveTextContent('unsent draft');
      api.saveChat.mockRejectedValueOnce(new PortalApiError(409, 'chat.stale', 'stale'));
      const loadsBefore = api.chat.mock.calls.length;
      // Someone else saved meanwhile: the server's row moved on.
      api.rows[0] = { ...api.rows[0], updated_at: '2026-12-24T08:30:00Z' };
      fireEvent.click(screen.getByText('rename-p1'));
      await waitFor(() => expect(api.chat.mock.calls.length).toBeGreaterThan(loadsBefore));
      expect(await screen.findByText(t.chatStaleReloaded)).toBeInTheDocument();
      expect(screen.getByTestId('input')).toHaveTextContent('unsent draft');
      // The next save names the reloaded base.
      fireEvent.click(screen.getByText('rename-p1'));
      await waitFor(() => expect(api.saveChat).toHaveBeenCalledTimes(2));
      expect(api.saveChat).toHaveBeenLastCalledWith('p1', {
        title: 'Renamed',
        base_updated_at: '2026-12-24T08:30:00Z',
      });
    });

    it('follows a run of a chat the caller cannot write, polling every 3 s only while it is open', async () => {
      expect(READ_ALONG_POLL_MS).toBe(3000);
      const api = makeApi([
        row('p1', '2026-12-24T07:00:00Z', { project_id: 'fp_1', shared: false, can_write: true }),
        row('p2', '2026-12-24T08:00:00Z', { project_id: 'fp_1', shared: true, can_write: false }),
      ]);
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
      mount(api, <Probe />);
      await waitFor(() => expect(screen.getByTestId('active')).toHaveTextContent('p2'));
      expect(screen.getByTestId('can-write')).toHaveTextContent('false');

      // The open reader chat polls at once, then every 3 s.
      await waitFor(() => expect(api.activeChatRuns.mock.calls.length).toBeGreaterThanOrEqual(2));
      const polled = api.activeChatRuns.mock.calls.length;
      await act(async () => {
        vi.advanceTimersByTime(READ_ALONG_POLL_MS);
      });
      expect(api.activeChatRuns.mock.calls).toHaveLength(polled + 1);

      // A writer's run starts: it is followed through its events.
      api.activeChatRuns.mockResolvedValue({
        data: [{ chat_id: 'p2', run_id: 'run_w', status: 'running' }],
      });
      await act(async () => {
        vi.advanceTimersByTime(READ_ALONG_POLL_MS);
      });
      await waitFor(() =>
        expect(FakeEventSource.instances.map((es) => es.url)).toContain(
          '/api/portal/chats/p2/runs/run_w/events',
        ),
      );

      // Leaving the chat for a private one the caller writes stops the poll.
      fireEvent.click(screen.getByText('select-p1'));
      await waitFor(() => expect(screen.getByTestId('can-write')).toHaveTextContent('true'));
      const stopped = api.activeChatRuns.mock.calls.length;
      await act(async () => {
        vi.advanceTimersByTime(READ_ALONG_POLL_MS * 3);
      });
      expect(api.activeChatRuns.mock.calls).toHaveLength(stopped);
    });

    it('follows another member’s run in a shared chat the caller can write', async () => {
      const api = makeApi([
        row('p1', '2026-12-24T08:00:00Z', { project_id: 'fp_1', shared: true, can_write: true }),
      ]);
      api.activeChatRuns.mockResolvedValue({
        data: [{ chat_id: 'p1', run_id: 'run_o', status: 'running' }],
      });
      mount(api, <Probe />);
      await waitFor(() =>
        expect(FakeEventSource.instances.map((es) => es.url)).toContain(
          '/api/portal/chats/p1/runs/run_o/events',
        ),
      );
    });

    it('does not poll a private project chat or a personal chat', async () => {
      const api = makeApi([
        row('p1', '2026-12-24T08:00:00Z', { project_id: 'fp_1', shared: false, can_write: true }),
      ]);
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
      mount(api, <Probe />);
      await waitFor(() => expect(screen.getByTestId('active')).toHaveTextContent('p1'));
      const before = api.activeChatRuns.mock.calls.length;
      await act(async () => {
        vi.advanceTimersByTime(READ_ALONG_POLL_MS * 2);
      });
      expect(api.activeChatRuns.mock.calls).toHaveLength(before);
    });

    describe('who may answer tool approvals', () => {
      const project = { project_id: 'fp_1', shared: true };
      const answerable = async (r: Row) => {
        const api = makeApi([r]);
        mount(api, <Probe />);
        await waitFor(() => expect(screen.getByTestId('active')).toHaveTextContent(r.id));
        return screen.getByTestId('can-answer').textContent;
      };
      const withTurn = (turn: string, extra: Partial<ChatSummary>) => ({
        ...row('p1', '2026-12-24T08:00:00Z', { ...project, ...extra }),
        content: { settings: { model: 'gpt-oss-20b', turn_user_id: turn }, messages: [] },
      });

      it('answers in a personal chat', async () => {
        expect(await answerable(row('p1', '2026-12-24T08:00:00Z'))).toBe('true');
      });
      it('answers for the member whose turn waits', async () => {
        expect(await answerable(withTurn('usr_me', { can_write: true, is_creator: false }))).toBe(
          'true',
        );
      });
      it('does not answer for a writer whose turn it is not', async () => {
        expect(await answerable(withTurn('usr_other', { can_write: true, is_creator: true }))).toBe(
          'false',
        );
      });
      it('does not answer for a reader', async () => {
        expect(await answerable(withTurn('usr_me', { can_write: false }))).toBe('false');
      });
      it('treats the creator’s turn as the default when none is recorded', async () => {
        expect(await answerable(withTurn('', { can_write: true, is_creator: true }))).toBe('true');
        cleanup();
        expect(await answerable(withTurn('', { can_write: true, is_creator: false }))).toBe(
          'false',
        );
      });
    });

    describe('approval controls in the transcript', () => {
      const waiting = (turn: string, extra: Partial<ChatSummary>): Row => ({
        ...row('p1', '2026-12-24T08:00:00Z', { project_id: 'fp_1', shared: true, ...extra }),
        content: {
          settings: { model: 'gpt-oss-20b', turn_user_id: turn },
          messages: [
            { id: 'm1', role: 'user', content: 'search it', status: 'complete' },
            {
              id: 'm2',
              role: 'assistant',
              content: '',
              status: 'complete',
              tool_calls: [{ id: 'c1', server_slug: 'web', tool: 'search', arguments: {} }],
              pending_approval: ['c1'],
            },
          ],
        },
      });

      it('offers allow and deny to the member whose turn waits', async () => {
        mount(makeApi([waiting('usr_me', { can_write: true })]), <Chat t={t} />);
        expect(
          await screen.findByRole('button', { name: t.chatApprovalAllow }),
        ).toBeInTheDocument();
      });

      it('shows the pending call without controls to a writer whose turn it is not', async () => {
        mount(makeApi([waiting('usr_other', { can_write: true })]), <Chat t={t} />);
        expect(await screen.findByText(/web · search/)).toBeInTheDocument();
        expect(screen.queryByRole('button', { name: t.chatApprovalAllow })).toBeNull();
      });

      it('shows the pending call without controls to a reader', async () => {
        mount(makeApi([waiting('usr_me', { can_write: false })]), <Chat t={t} />);
        expect(await screen.findByText(/web · search/)).toBeInTheDocument();
        expect(screen.queryByRole('button', { name: t.chatApprovalAllow })).toBeNull();
      });
    });

    it('does not poll while the page is hidden', async () => {
      const api = makeApi([
        row('p2', '2026-12-24T08:00:00Z', { project_id: 'fp_1', shared: true, can_write: false }),
      ]);
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
      const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
      mount(api, <Probe />);
      await waitFor(() => expect(screen.getByTestId('can-write')).toHaveTextContent('false'));
      const before = api.activeChatRuns.mock.calls.length;
      await act(async () => {
        vi.advanceTimersByTime(READ_ALONG_POLL_MS * 3);
      });
      expect(api.activeChatRuns.mock.calls).toHaveLength(before);
      visibility.mockRestore();
    });

    it('disables the composer for a reader', async () => {
      const api = makeApi([
        row('p2', '2026-12-24T08:00:00Z', { project_id: 'fp_1', shared: true, can_write: false }),
      ]);
      mount(api, <Chat t={t} />);
      expect(await screen.findByText(t.chatReaderNote)).toBeInTheDocument();
      expect(
        screen.getByRole('textbox', { name: new RegExp(`^${t.messageLabel}`) }),
      ).toBeDisabled();
      expect(screen.getByRole('button', { name: t.send })).toBeDisabled();
    });

    it('keeps the composer open for a writer', async () => {
      const api = makeApi([
        row('p1', '2026-12-24T08:00:00Z', { project_id: 'fp_1', shared: true, can_write: true }),
      ]);
      mount(api, <Chat t={t} />);
      await screen.findByRole('textbox', { name: new RegExp(`^${t.messageLabel}`) });
      expect(screen.queryByText(t.chatReaderNote)).toBeNull();
      expect(
        screen.getByRole('textbox', { name: new RegExp(`^${t.messageLabel}`) }),
      ).not.toBeDisabled();
    });
  });
}
