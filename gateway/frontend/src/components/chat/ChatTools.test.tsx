// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { act } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { Chat } from '../Chat';
import { ChatStoreProvider } from './ChatStore';
import { ToastProvider } from '../shared/ToastProvider';
import { messages } from '../../i18n';
import type { McpServerRef, ModelOption } from '../../api';
import { PortalApiError } from '../../api/transport';
import { formatPortalError } from '../shared/format';
import { formatBytes } from '../shared/formatBytes';
import { downloadBinary } from '../shared/downloadBinary';
import { downloadText } from '../shared/download';

vi.mock('../shared/downloadBinary', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../shared/downloadBinary')>()),
  downloadBinary: vi.fn(async () => true),
}));
vi.mock('../shared/download', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../shared/download')>()),
  downloadText: vi.fn(),
}));

const t = messages.en;

class FakeEventSource {
  static instances: FakeEventSource[] = [];
  listeners: Record<string, ((e: MessageEvent) => void)[]> = {};
  onerror: (() => void) | null = null;
  constructor(public url: string) {
    FakeEventSource.instances.push(this);
  }
  addEventListener(type: string, fn: (e: MessageEvent) => void) {
    (this.listeners[type] ??= []).push(fn);
  }
  emit(type: string, data: unknown) {
    act(() => {
      for (const fn of this.listeners[type] ?? [])
        fn({ data: JSON.stringify(data) } as MessageEvent);
    });
  }
  close() {}
}

function installLocalStorage(seed: Record<string, string> = {}) {
  const store = new Map<string, string>(Object.entries(seed));
  vi.stubGlobal('localStorage', {
    getItem: (k: string) => (store.has(k) ? store.get(k)! : null),
    setItem: (k: string, v: string) => void store.set(k, String(v)),
    removeItem: (k: string) => void store.delete(k),
    clear: () => store.clear(),
    key: (i: number) => Array.from(store.keys())[i] ?? null,
    get length() {
      return store.size;
    },
  } satisfies Storage);
}

const servers: McpServerRef[] = [
  { id: 'a', slug: 'search', name: 'Search', kind: 'builtin_web_search', approval: 'required' },
  { id: 'b', slug: 'images', name: 'Images', kind: 'builtin_images', approval: 'auto' },
];

const toolDoc = (extra: Record<string, unknown> = {}, pending: string[] | null = ['c1']) => ({
  settings: { model: 'm', mcp_server_ids: ['a', 'gone'], ...extra },
  messages: [
    { id: 'u1', role: 'user', content: 'find it' },
    {
      id: 'a1',
      role: 'assistant',
      content: '',
      status: pending ? 'awaiting_approval' : 'complete',
      tool_calls: [
        { id: 'c1', server_slug: 'search', tool: 'web_search', arguments: { q: 'cats' } },
        { id: 'c2', server_slug: 'images', tool: 'generate_image', arguments: {} },
      ],
      ...(pending ? { pending_approval: pending } : {}),
    },
    { id: 'tm2', role: 'tool', tool_call_id: 'c2', content: 'made one', outcome: 'ok' },
  ],
});

type Row = { id: string; title: string; pending_approval?: boolean; content: unknown };

function setup(
  rows: Row[],
  opts: { models?: ModelOption[]; active?: { chat_id: string; run_id: string }[] } = {},
) {
  const api = {
    chats: vi.fn(async () => ({
      data: rows.map(({ content: _c, ...r }) => ({
        created_at: '',
        updated_at: '2026-01-01',
        ...r,
      })),
    })),
    chat: vi.fn(async (id: string) => rows.find((r) => r.id === id)),
    createChat: vi.fn(async (body: { content: unknown }) => ({
      id: 'new',
      title: '',
      created_at: '',
      updated_at: '2026-01-02',
      content: body.content,
    })),
    saveChat: vi.fn(async (id: string, body: { title: string }) => ({
      id,
      title: body.title,
      updated_at: '2026-01-03',
    })),
    saveChatKeepalive: vi.fn(),
    activeChatRuns: vi.fn(async () => ({ data: opts.active ?? [] })),
    chatMcpServers: vi.fn(async (_id: string) => servers),
    myMcpServers: vi.fn(async () => servers),
    postApprovals: vi.fn(async (_id: string, _b: unknown) => ({ run_id: 'run_2' })),
    startChatRun: vi.fn(async (chatId: string, _b: unknown) => ({
      run_id: 'run_9',
      chat_id: chatId,
      status: 'running' as const,
    })),
  };
  const apiProxy = new Proxy(api, {
    get: (target, prop: string) =>
      prop in target ? (target as never)[prop] : vi.fn(async () => undefined),
  });
  const models: ModelOption[] = opts.models ?? [
    { id: 'm', display_name: 'm', flavors: ['openai'], loading_on_count: 0 },
  ];
  render(
    <ToastProvider>
      <ChatStoreProvider
        api={apiProxy as never}
        models={models}
        tokens={[]}
        onRefresh={vi.fn()}
        t={t}
        locale="en"
      >
        <Chat t={t} />
      </ChatStoreProvider>
    </ToastProvider>,
  );
  return Object.assign(api, { rows });
}

describe('chat tools', () => {
  beforeEach(() => {
    installLocalStorage();
    FakeEventSource.instances = [];
    vi.stubGlobal('EventSource', FakeEventSource as unknown as typeof EventSource);
  });
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it('lists the chat servers in the picker and marks a selected id that is no longer offered', async () => {
    const api = setup([{ id: 'c', title: 'T', content: toolDoc({}, null) }]);
    // The count is what the chat can use now: the lapsed id does not count.
    const button = await screen.findByRole('button', { name: t.chatToolsPickerCount(1) });
    expect(api.chatMcpServers).toHaveBeenCalledWith('c');
    fireEvent.click(button);
    const group = await screen.findByRole('group', { name: t.chatToolsPickerLabel });
    const boxes = within(group).getAllByRole('checkbox');
    expect(boxes).toHaveLength(3);
    expect(within(group).getByRole('checkbox', { name: /Search/ })).toBeChecked();
    expect(within(group).getByRole('checkbox', { name: /Images/ })).not.toBeChecked();
    const lapsed = within(group).getByRole('checkbox', {
      name: `gone · ${t.chatToolsNoLongerAvailable}`,
    });
    expect(lapsed).toBeChecked();
    // Unticking the lapsed entry is how the user drops it from the chat for good.
    fireEvent.click(lapsed);
    expect(within(group).queryByRole('checkbox', { name: /gone/ })).toBeNull();
  });

  it('exposes the picker trigger state for assistive technology', async () => {
    setup([{ id: 'c', title: 'T', content: toolDoc({}, null) }]);
    const button = await screen.findByRole('button', { name: t.chatToolsPickerCount(1) });
    expect(button).toHaveAttribute('aria-expanded', 'false');
    fireEvent.click(button);
    expect(button).toHaveAttribute('aria-expanded', 'true');
    const group = await screen.findByRole('group', { name: t.chatToolsPickerLabel });
    expect(button.getAttribute('aria-controls')).toBe(group.closest('[id]')?.id);
  });

  it('keeps the stored selection when a save happens while no server is offered', async () => {
    const api = setup([{ id: 'c', title: 'T', content: toolDoc({}, null) }]);
    api.chatMcpServers.mockResolvedValue([]);
    // The picker still shows (the chat has a selection); ticking always allow schedules a save.
    const always = await screen.findByRole('checkbox', { name: t.chatToolsAlwaysAllow });
    await waitFor(() => expect(api.chatMcpServers).toHaveBeenCalled());
    fireEvent.click(always);
    await waitFor(() => expect(api.saveChat).toHaveBeenCalled(), { timeout: 3000 });
    for (const call of api.saveChat.mock.calls) {
      const body = call[1] as unknown as { content: { settings: Record<string, unknown> } };
      expect(body.content.settings.mcp_server_ids).toEqual(['a', 'gone']);
    }
  });

  it('sends the stored selection in the run body, lapsed ids included', async () => {
    const api = setup([{ id: 'c', title: 'T', content: toolDoc({}, null) }]);
    await screen.findByRole('button', { name: t.chatToolsPickerCount(1) });
    fireEvent.change(screen.getByLabelText(t.messageLabel), { target: { value: 'again' } });
    fireEvent.click(screen.getByRole('button', { name: t.send }));
    await waitFor(() => expect(api.startChatRun).toHaveBeenCalled());
    const body = api.startChatRun.mock.calls[0][1] as { settings: Record<string, unknown> };
    // The gateway narrows the selection on every round; the client sends what the user chose.
    expect(body.settings.mcp_server_ids).toEqual(['a', 'gone']);
  });

  it('does not judge a newly opened chat by the previous chat list', async () => {
    const api = setup([
      { id: 'c', title: 'T', content: toolDoc({}, null) },
      { id: 'd', title: 'U', content: toolDoc({ mcp_server_ids: ['a', 'b'] }, null) },
    ]);
    // c's list offers only Search; d's list (still in flight below) offers both.
    api.chatMcpServers.mockResolvedValueOnce([servers[0]]);
    await screen.findByRole('button', { name: t.chatToolsPickerCount(1) });
    let release: (list: McpServerRef[]) => void = () => {};
    api.chatMcpServers.mockImplementationOnce(
      () => new Promise<McpServerRef[]>((resolve) => (release = resolve)),
    );
    fireEvent.click(screen.getByText('U'));
    // While d's list loads, its selection is taken as it is, not narrowed by c's list.
    expect(await screen.findByRole('button', { name: t.chatToolsPickerCount(2) })).toBeVisible();
    await act(async () => release(servers));
    expect(screen.getByRole('button', { name: t.chatToolsPickerCount(2) })).toBeVisible();
  });

  it('disables the picker with a hint for a model that reports no tool support', async () => {
    setup([{ id: 'c', title: 'T', content: toolDoc({}, null) }], {
      models: [
        { id: 'm', display_name: 'm', flavors: ['openai'], loading_on_count: 0, tools: false },
      ],
    });
    const button = await screen.findByRole('button', { name: /Tools/ });
    await waitFor(() => expect(button).toBeDisabled());
    expect(screen.getByText(t.chatToolsUnsupported)).toBeInTheDocument();
  });

  it('shows a tool block with server, tool and arguments and the result collapsed', async () => {
    setup([{ id: 'c', title: 'T', content: toolDoc({}, null) }]);
    const blocks = await screen.findAllByTestId('tool-call');
    expect(blocks).toHaveLength(2);
    expect(blocks[0]).toHaveTextContent('search · web_search');
    expect(blocks[0]).toHaveTextContent('"q": "cats"');
    const result = within(blocks[1]).getByTestId('tool-result') as HTMLDetailsElement;
    expect(result.open).toBe(false);
    expect(result).toHaveTextContent('made one');
    // no empty bubble for the round: a single assistant article
    expect(document.querySelectorAll('article[data-role="assistant"]')).toHaveLength(1);
  });

  it('shows the images of a tool result inline, outside the collapsed blocks', async () => {
    const doc = toolDoc({}, null);
    doc.messages[2] = {
      id: 'tm2',
      role: 'tool',
      tool_call_id: 'c2',
      content: [
        { type: 'text', text: 'made one' },
        { type: 'image_url', image_url: { url: '/api/portal/chats/c/blobs/cat.png' } },
      ],
      outcome: 'ok',
    } as never;
    setup([{ id: 'c', title: 'T', content: doc }]);
    const img = await screen.findByRole('img', { name: t.chatToolCallImageAlt });
    expect(img).toHaveAttribute('src', '/api/portal/chats/c/blobs/cat.png');
    // Not inside a closed <details>: the image is seen without expanding anything.
    for (let el = img.parentElement; el; el = el.parentElement) {
      if (el instanceof HTMLDetailsElement) expect(el.open).toBe(true);
    }
  });

  describe('tool result downloads', () => {
    const resultDoc = (content: unknown) => {
      const doc = toolDoc({}, null);
      doc.messages[2] = {
        id: 'tm2',
        role: 'tool',
        tool_call_id: 'c2',
        content,
        outcome: 'ok',
      } as never;
      return doc;
    };
    const withImage = (text: string) => [
      { type: 'text', text },
      { type: 'image_url', image_url: { url: '/api/portal/chat-blobs/cat' } },
    ];

    beforeEach(() => {
      vi.mocked(downloadBinary).mockClear();
      vi.mocked(downloadBinary).mockResolvedValue(true);
      vi.mocked(downloadText).mockClear();
    });

    it('saves the text and the image of a result under tool names', async () => {
      setup([{ id: 'c', title: 'T', content: resultDoc(withImage('made one')) }]);
      fireEvent.click(await screen.findByRole('button', { name: t.chatDownloadToolResult }));
      expect(downloadText).toHaveBeenCalledWith(
        'tool-images-generate_image-c2.txt',
        'made one',
        'text/plain',
      );
      fireEvent.click(screen.getByRole('button', { name: t.chatDownloadImage }));
      expect(downloadBinary).toHaveBeenCalledTimes(1);
      const [name, url] = vi.mocked(downloadBinary).mock.calls[0];
      expect(url).toBe('/api/portal/chat-blobs/cat');
      expect(typeof name === 'function' && name('png')).toBe('tool-images-generate_image-c2-1.png');
    });

    const withFile = [
      { type: 'text', text: 'made one' },
      {
        type: 'file',
        file: {
          url: '/api/portal/chat-blobs/blob_1',
          name: 'report.pdf',
          mime_type: 'application/pdf',
          size: 2048,
        },
      },
    ];

    it('shows the files of a tool result as chips with name, type and size', async () => {
      setup([{ id: 'c', title: 'T', content: resultDoc(withFile) }]);
      const chips = await screen.findByTestId('tool-result-files');
      expect(chips).toHaveTextContent('report.pdf');
      expect(chips).toHaveTextContent('application/pdf');
      expect(chips).toHaveTextContent(formatBytes(2048));
      fireEvent.click(screen.getByRole('button', { name: t.chatToolFileDownload }));
      expect(downloadBinary).toHaveBeenCalledWith('report.pdf', '/api/portal/chat-blobs/blob_1');
    });

    const fileResult = (file: Record<string, unknown>) => resultDoc([{ type: 'file', file }]);

    it('names an unnamed blob file after its id and an unnamed data: file `file`', async () => {
      setup([
        {
          id: 'c',
          title: 'T',
          content: fileResult({ url: '/api/portal/chat-blobs/blob_9' }),
        },
      ]);
      fireEvent.click(await screen.findByRole('button', { name: t.chatToolFileDownload }));
      const name = vi.mocked(downloadBinary).mock.calls[0][0];
      expect(typeof name === 'function' && name('pdf')).toBe('blob_9.pdf');
      cleanup();
      vi.mocked(downloadBinary).mockClear();
      setup([
        {
          id: 'c',
          title: 'T',
          content: fileResult({ url: 'data:application/pdf;base64,QUJDREVGRw==' }),
        },
      ]);
      const chips = await screen.findByTestId('tool-result-files');
      expect(chips).not.toHaveTextContent('base64');
      fireEvent.click(screen.getByRole('button', { name: t.chatToolFileDownload }));
      const dataName = vi.mocked(downloadBinary).mock.calls[0][0];
      expect(typeof dataName === 'function' && dataName('pdf')).toBe('file.pdf');
    });

    it('shows a chip with only a name, and strips bidi controls from the name', async () => {
      setup([
        {
          id: 'c',
          title: 'T',
          content: fileResult({ url: '/api/portal/chat-blobs/blob_1', name: 'a\u202Eexe.pdf' }),
        },
      ]);
      const chips = await screen.findByTestId('tool-result-files');
      expect(chips).toHaveTextContent('aexe.pdf');
      expect(chips.textContent).not.toContain('\u202E');
      fireEvent.click(screen.getByRole('button', { name: t.chatToolFileDownload }));
      expect(downloadBinary).toHaveBeenCalledWith('aexe.pdf', '/api/portal/chat-blobs/blob_1');
    });

    it('a failed file download shows an inline alert', async () => {
      vi.mocked(downloadBinary).mockResolvedValue(false);
      setup([{ id: 'c', title: 'T', content: resultDoc(withFile) }]);
      fireEvent.click(await screen.findByRole('button', { name: t.chatToolFileDownload }));
      expect(await screen.findByRole('alert')).toHaveTextContent(t.chatToolFileDownloadError);
    });

    it('saves a JSON result as a json file', async () => {
      setup([{ id: 'c', title: 'T', content: resultDoc('{"a":1}') }]);
      fireEvent.click(await screen.findByRole('button', { name: t.chatDownloadToolResult }));
      expect(downloadText).toHaveBeenCalledWith(
        'tool-images-generate_image-c2.json',
        '{"a":1}',
        'application/json',
      );
    });

    it('shows an error when an image download fails', async () => {
      vi.mocked(downloadBinary).mockResolvedValue(false);
      setup([{ id: 'c', title: 'T', content: resultDoc(withImage('made one')) }]);
      fireEvent.click(await screen.findByRole('button', { name: t.chatDownloadImage }));
      expect(await screen.findByRole('alert')).toHaveTextContent(t.chatImageDownloadError);
    });

    it('offers no download for a call without a result', async () => {
      const doc = toolDoc({}, null);
      doc.messages.pop();
      setup([{ id: 'c', title: 'T', content: doc }]);
      await screen.findAllByTestId('tool-call');
      expect(screen.queryByRole('button', { name: t.chatDownloadToolResult })).toBeNull();
      expect(screen.queryByRole('button', { name: t.chatDownloadImage })).toBeNull();
    });
  });

  it('renders approval controls from a reloaded document and posts the decisions', async () => {
    const api = setup([{ id: 'c', title: 'T', content: toolDoc() }]);
    const group = await screen.findByTestId('tool-approval');
    const submit = within(group).getByRole('button', { name: t.chatApprovalSubmit });
    expect(submit).toBeDisabled();
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalAllow }));
    fireEvent.click(within(group).getByRole('checkbox', { name: t.chatToolsAlwaysAllow }));
    await waitFor(() => expect(submit).toBeEnabled());
    fireEvent.click(submit);
    await waitFor(() =>
      expect(api.postApprovals).toHaveBeenCalledWith('c', {
        decisions: [{ call_id: 'c1', allow: true }],
        always_allow_chat: true,
      }),
    );
    expect(FakeEventSource.instances.at(-1)?.url).toContain('/runs/run_2/events');
    await waitFor(() => expect(screen.queryByTestId('tool-approval')).toBeNull());
  });

  it('shows the sidebar badge for a chat with pending_approval', async () => {
    setup([{ id: 'c', title: 'T', pending_approval: true, content: toolDoc() }]);
    expect(await screen.findByTestId('chat-approval-c')).toBeInTheDocument();
  });

  it('notifies when a run ends awaiting approval and shows the controls', async () => {
    const doc = toolDoc();
    setup([{ id: 'c', title: 'Cats', content: doc }], {
      active: [{ chat_id: 'c', run_id: 'run_1' }],
    });
    await waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(0));
    const es = FakeEventSource.instances[0];
    es.emit('done', { status: 'awaiting_approval' });
    expect(await screen.findByText(t.chatApprovalNotification('Cats'))).toBeInTheDocument();
    expect(await screen.findByTestId('chat-approval-c')).toBeInTheDocument();
  });

  it('adds tool calls and results from live events in order, without empty bubbles', async () => {
    setup(
      [
        {
          id: 'c',
          title: 'T',
          content: {
            settings: { model: 'm' },
            messages: [{ id: 'u1', role: 'user', content: 'go' }],
          },
        },
      ],
      {
        active: [{ chat_id: 'c', run_id: 'run_1' }],
      },
    );
    await waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(0));
    const es = FakeEventSource.instances[0];
    es.emit('tool_call', {
      type: 'tool_call',
      call: { id: 'k1', server_slug: 'search', tool: 'web_search', arguments: { q: 'x' } },
    });
    expect(await screen.findByTestId('tool-call')).toHaveTextContent('search · web_search');
    es.emit('tool_result', {
      type: 'tool_result',
      call_id: 'k1',
      outcome: 'canceled',
      content: 'r',
    });
    expect(await screen.findByText(t.chatToolOutcomeCanceled)).toBeInTheDocument();
    es.emit('delta', { content: 'final answer' });
    expect(await screen.findByText('final answer')).toBeInTheDocument();
    expect(document.querySelectorAll('article[data-role="assistant"]')).toHaveLength(2);
  });

  it('seeds new chats with the default servers preference', async () => {
    installLocalStorage({ 'op.pref.mcp_default_server_ids': JSON.stringify(['b']) });
    const api = setup([]);
    await waitFor(() => expect(api.createChat).toHaveBeenCalled());
    const body = api.createChat.mock.calls[0][0] as {
      content: { settings: Record<string, unknown> };
    };
    expect(body.content.settings.mcp_server_ids).toEqual(['b']);
  });

  it('writes the picker selection as the default preference', async () => {
    const api = setup([{ id: 'c', title: 'T', content: toolDoc({}, null) }]);
    fireEvent.click(await screen.findByRole('button', { name: t.chatToolsPickerCount(1) }));
    fireEvent.click(await screen.findByRole('button', { name: t.chatToolsSetDefault }));
    expect(JSON.parse(localStorage.getItem('op.pref.mcp_default_server_ids') ?? 'null')).toEqual([
      'a',
    ]);
    expect(api.chatMcpServers).toHaveBeenCalled();
  });

  it('puts the approved calls results with their round when a continuation snapshot comes first', async () => {
    setup([{ id: 'c', title: 'T', content: toolDoc() }]);
    const group = await screen.findByTestId('tool-approval');
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalAllow }));
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalSubmit }));
    await waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(0));
    const es = FakeEventSource.instances.at(-1)!;
    es.emit('snapshot', { status: 'running', content: '' });
    es.emit('tool_result', { type: 'tool_result', call_id: 'c1', outcome: 'ok', content: 'cats' });
    const blocks = await screen.findAllByTestId('tool-call');
    expect(within(blocks[0]).getByTestId('tool-result')).toHaveTextContent('cats');
    expect(blocks[0]).not.toHaveTextContent(t.chatToolCallRunning);
  });

  it('adopts the stored document after a run ends awaiting approval and shows the controls', async () => {
    const rows: Row[] = [
      {
        id: 'c',
        title: 'Cats',
        content: {
          settings: { model: 'm' },
          messages: [{ id: 'u1', role: 'user', content: 'go' }],
        },
      },
    ];
    const api = setup(rows, { active: [{ chat_id: 'c', run_id: 'run_1' }] });
    await waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(0));
    const before = api.chat.mock.calls.length;
    api.rows[0].content = toolDoc();
    FakeEventSource.instances[0].emit('done', { status: 'awaiting_approval' });
    await waitFor(() => expect(api.chat.mock.calls.length).toBeGreaterThan(before));
    expect(await screen.findByTestId('tool-approval')).toBeInTheDocument();
  });

  it('sends an explicit Deny, and allows undecided calls when always allow is ticked', async () => {
    const api = setup([{ id: 'c', title: 'T', content: toolDoc() }]);
    let group = await screen.findByTestId('tool-approval');
    expect(group).toHaveTextContent(t.chatApprovalHint);
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalDeny }));
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalSubmit }));
    await waitFor(() =>
      expect(api.postApprovals).toHaveBeenCalledWith('c', {
        decisions: [{ call_id: 'c1', allow: false }],
      }),
    );
    cleanup();
    const api2 = setup([{ id: 'c', title: 'T', content: toolDoc() }]);
    group = await screen.findByTestId('tool-approval');
    fireEvent.click(within(group).getByRole('checkbox', { name: t.chatToolsAlwaysAllow }));
    expect(group).toHaveTextContent(t.chatApprovalHintAlways);
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalSubmit }));
    // The undecided call is allowed, and the answer turns the chat's always allow on.
    await waitFor(() =>
      expect(api2.postApprovals).toHaveBeenCalledWith('c', {
        decisions: [{ call_id: 'c1', allow: true }],
        always_allow_chat: true,
      }),
    );
    await waitFor(() => expect(screen.queryByTestId('tool-approval')).toBeNull());
  });

  it('labels chat.no_pending_approval and refetches the chat on that answer', async () => {
    const err = new PortalApiError(409, 'chat.no_pending_approval', 'none');
    expect(formatPortalError(err, t)).toContain(t.errorChatNoPendingApproval);
    const api = setup([{ id: 'c', title: 'T', content: toolDoc() }]);
    api.postApprovals.mockRejectedValueOnce(err);
    const group = await screen.findByTestId('tool-approval');
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalAllow }));
    const before = api.chat.mock.calls.length;
    api.rows[0].content = toolDoc({}, null);
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalSubmit }));
    await waitFor(() => expect(api.chat.mock.calls.length).toBeGreaterThan(before));
    await waitFor(() => expect(screen.queryByTestId('tool-approval')).toBeNull());
  });

  it('keeps the approval notice until it is closed', async () => {
    setup([{ id: 'c', title: 'Cats', content: toolDoc() }], {
      active: [{ chat_id: 'c', run_id: 'run_1' }],
    });
    await waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(0));
    FakeEventSource.instances[0].emit('done', { status: 'awaiting_approval' });
    const notice = await screen.findByText(t.chatApprovalNotification('Cats'));
    expect(notice.closest('[role="alert"]')).toBeInTheDocument();
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.getByText(t.chatApprovalNotification('Cats'))).toBeInTheDocument();
  });

  it('dismisses the approval notice when the approval is answered', async () => {
    const api = setup([{ id: 'c', title: 'Cats', content: toolDoc() }], {
      active: [{ chat_id: 'c', run_id: 'run_1' }],
    });
    await waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(0));
    FakeEventSource.instances[0].emit('done', { status: 'awaiting_approval' });
    expect(await screen.findByText(t.chatApprovalNotification('Cats'))).toBeInTheDocument();
    const group = await screen.findByTestId('tool-approval');
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalAllow }));
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalSubmit }));
    await waitFor(() => expect(api.postApprovals).toHaveBeenCalled());
    await waitFor(() =>
      expect(screen.queryByText(t.chatApprovalNotification('Cats'))).not.toBeInTheDocument(),
    );
  });

  it('keeps one approval notice per chat across approval rounds', async () => {
    setup([{ id: 'c', title: 'Cats', content: toolDoc() }], {
      active: [{ chat_id: 'c', run_id: 'run_1' }],
    });
    await waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(0));
    FakeEventSource.instances[0].emit('done', { status: 'awaiting_approval' });
    expect(await screen.findByText(t.chatApprovalNotification('Cats'))).toBeInTheDocument();
    // The next round: the user answers, the continuation runs and stops at a new approval.
    const group = await screen.findByTestId('tool-approval');
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalAllow }));
    fireEvent.click(within(group).getByRole('button', { name: t.chatApprovalSubmit }));
    await waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(1));
    FakeEventSource.instances.at(-1)!.emit('done', { status: 'awaiting_approval' });
    await waitFor(() =>
      expect(screen.getAllByText(t.chatApprovalNotification('Cats'))).toHaveLength(1),
    );
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.getAllByText(t.chatApprovalNotification('Cats'))).toHaveLength(1);
  });

  it('dismisses the approval notice when a new message is sent', async () => {
    const api = setup([{ id: 'c', title: 'Cats', content: toolDoc() }], {
      active: [{ chat_id: 'c', run_id: 'run_1' }],
    });
    await waitFor(() => expect(FakeEventSource.instances.length).toBeGreaterThan(0));
    FakeEventSource.instances[0].emit('done', { status: 'awaiting_approval' });
    expect(await screen.findByText(t.chatApprovalNotification('Cats'))).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText(t.messageLabel), { target: { value: 'no, other' } });
    fireEvent.click(screen.getByRole('button', { name: t.send }));
    await waitFor(() => expect(api.startChatRun).toHaveBeenCalled());
    await waitFor(() =>
      expect(screen.queryByText(t.chatApprovalNotification('Cats'))).not.toBeInTheDocument(),
    );
  });
});
