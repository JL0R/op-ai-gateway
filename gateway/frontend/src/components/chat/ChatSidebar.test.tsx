// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ChatSidebar } from './ChatSidebar';
import { ChatStoreContext, type ChatStore } from './ChatStore';
import {
  DEFAULT_AUDIO_SETTINGS,
  DEFAULT_IMAGE_SETTINGS,
  DEFAULT_TRANSCRIPTION_SETTINGS,
} from './chatDoc';
import { messages, type Locale } from '../../i18n';

// A minimal fake store injected via the context — the sidebar only reads the
// multi-chat surface + the actions, so the streaming/settings fields can be
// bare defaults.
function makeStore(overrides: Partial<ChatStore> = {}): ChatStore {
  return {
    agentTemplateId: '',
    markAgentChat: () => {},
    agentApi: null,
    chatSuggest: null,
    refreshModelListing: () => {},
    messages: [],
    streaming: false,
    runningChatIds: new Set(),
    isChatRunning: () => false,
    input: '',
    images: [],
    audio: null,
    audioConverting: false,
    model: '',
    systemPrompt: '',
    temperature: 1,
    maxTokens: 0,
    selectedTokenId: '',
    chatModels: [],
    modelsLoading: false,
    modelOptions: [],
    usableTokens: [],
    manageableServers: [],
    serverOverride: '',
    serverOverrideForceUnreachable: false,
    reasoningEffort: '',
    effectiveReasoning: undefined,
    setReasoningEffort: vi.fn(),
    setServerOverride: vi.fn(),
    setServerOverrideForceUnreachable: vi.fn(),
    serverOverrideLocksChat: false,
    effectiveServerOverride: '',
    effectiveServerOverrideForce: false,
    serverOverrideModels: [],
    overrideModel: '',
    overrideLocksModel: false,
    modelAvailable: true,
    modelVisionCapable: true,
    modelImageCapable: false,
    modelImageEdit: false,
    modelSpeechCapable: false,
    modelTranscriptionCapable: false,
    attachMode: 'vision',
    modelImageOptions: null,
    modelVoices: [],
    speechStreaming: false,
    speechLanguage: false,
    speechVoiceDesign: false,
    transcriptionStreaming: false,
    chatKind: '',
    imageSettings: DEFAULT_IMAGE_SETTINGS,
    setImageSettings: vi.fn(),
    audioSettings: DEFAULT_AUDIO_SETTINGS,
    setAudioSettings: vi.fn(),
    pendingAudioRetention: null,
    confirmAudioRetention: vi.fn(),
    cancelAudioRetention: vi.fn(),
    transcriptionSettings: DEFAULT_TRANSCRIPTION_SETTINGS,
    setTranscriptionSettings: vi.fn(),
    runKind: undefined,
    runElapsedMs: undefined,
    runAudioLive: false,
    runAudioMuted: false,
    muteAudio: vi.fn(),
    abortAudio: vi.fn(),
    chats: [
      { id: 'c1', title: 'First chat', created_at: '', updated_at: '2026-07-17T13:00:00Z' },
      { id: 'c2', title: '', created_at: '', updated_at: '2026-07-17T12:00:00Z' },
    ],
    activeChatId: 'c1',
    chatsLoading: false,
    activeChatCanWrite: true,
    canAnswerApprovals: true,
    fileProjects: [],
    refreshFileProjects: vi.fn(),
    refreshChats: vi.fn(),
    newProjectChat: vi.fn(),
    selectChat: vi.fn(),
    deleteChat: vi.fn(),
    renameChat: vi.fn(),
    send: vi.fn(),
    stop: vi.fn(),
    newChat: vi.fn(),
    setInput: vi.fn(),
    handleFiles: vi.fn(async () => {}),
    attachImageFile: vi.fn(async () => {}),
    removeImage: vi.fn(),
    attachRecording: vi.fn(async () => {}),
    removeAudio: vi.fn(),
    liveSession: { state: 'idle', transcript: '' },
    startLiveTranscription: vi.fn(),
    stopLiveTranscription: vi.fn(),
    abortLiveTranscription: vi.fn(),
    keepLiveTranscript: vi.fn(),
    voiceChat: {
      state: 'off',
      liveTranscript: '',
      answerPreview: '',
      error: null,
      paused: false,
      micMuted: false,
      muted: false,
      audioPlaying: false,
      audioSection: null,
      start: vi.fn(),
      stop: vi.fn(),
      pushStart: vi.fn(),
      pushEnd: vi.fn(),
      cancel: vi.fn(),
      pause: vi.fn(),
      resume: vi.fn(),
      stopSpeaking: vi.fn(),
      toggleMicMute: vi.fn(),
      toggleMute: vi.fn(),
    },
    voiceChatOffered: false,
    voiceChatCapable: false,
    voiceChatGap: 'llm',
    voiceChatModels: {
      ready: false,
      llm: '',
      asr: { options: [], pick: '', used: '', set: vi.fn() },
      tts: { options: [], pick: '', used: '', set: vi.fn() },
      voice: { voices: [], value: '', set: vi.fn() },
      systemPrompt: { value: '', set: vi.fn() },
    },
    onResynthSection: undefined,
    mask: null,
    handleMaskFile: vi.fn(async () => {}),
    removeMask: vi.fn(),
    composerFocusRequest: 0,
    setModel: vi.fn(),
    setSystemPrompt: vi.fn(),
    setTemperature: vi.fn(),
    setMaxTokens: vi.fn(),
    setSelectedTokenId: vi.fn(),
    mcpServers: [],
    mcpServersLoaded: false,
    mcpServerIds: [],
    setMcpServerIds: vi.fn(),
    toolsCapable: true,
    mcpDefaultServerIds: [],
    saveMcpServersAsDefault: vi.fn(),
    toolsAlwaysAllow: false,
    setToolsAlwaysAllow: vi.fn(),
    answerApprovals: vi.fn(async () => {}),
    handlersFor: vi.fn(() => ({
      onEdit: () => {},
      onRegenerate: () => {},
      onRefine: () => {},
      onDeleteAudio: () => {},
    })),
    ...overrides,
  };
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function renderSidebar(store: ChatStore, collapsed = false, onToggle = vi.fn()) {
    render(
      <ChatStoreContext.Provider value={store}>
        <ChatSidebar t={t} collapsed={collapsed} onToggleCollapse={onToggle} />
      </ChatStoreContext.Provider>,
    );
    return { onToggle };
  }

  afterEach(cleanup);

  describe(`ChatSidebar [${locale}]`, () => {
    it('renders the chat list (untitled rows fall back to the placeholder)', () => {
      renderSidebar(makeStore());
      expect(screen.getByText('First chat')).toBeInTheDocument();
      // The empty-title chat shows the localized placeholder.
      expect(screen.getByText(t.chatUntitled)).toBeInTheDocument();
    });

    it('shows a loading state while chatsLoading', () => {
      renderSidebar(makeStore({ chatsLoading: true, chats: [] }));
      expect(screen.getByRole('status')).toHaveTextContent(t.loading);
    });

    it('shows the empty state when there are no chats', () => {
      renderSidebar(makeStore({ chats: [], activeChatId: null }));
      expect(screen.getByText(t.chatListEmpty)).toBeInTheDocument();
    });

    it("calls newChat when 'Neuer Chat' is clicked", () => {
      const store = makeStore();
      renderSidebar(store);
      fireEvent.click(screen.getByRole('button', { name: t.chatNewChat }));
      expect(store.newChat).toHaveBeenCalledTimes(1);
    });

    it('calls selectChat when a row is clicked', () => {
      const store = makeStore();
      renderSidebar(store);
      fireEvent.click(screen.getByRole('button', { name: t.chatUntitled }));
      expect(store.selectChat).toHaveBeenCalledWith('c2');
    });

    it('deletes a chat after confirming', () => {
      const store = makeStore();
      renderSidebar(store);
      // Open the confirm dialog from the first row's delete action.
      fireEvent.click(screen.getAllByRole('button', { name: t.chatDelete })[0]);
      const dialog = screen.getByRole('dialog');
      expect(within(dialog).getByText(t.chatDeleteConfirm)).toBeInTheDocument();
      fireEvent.click(within(dialog).getByRole('button', { name: t.chatDelete }));
      expect(store.deleteChat).toHaveBeenCalledWith('c1');
    });

    it('copies the chat id to the clipboard from the copy action', () => {
      const writeText = vi.fn().mockResolvedValue(undefined);
      Object.assign(navigator, { clipboard: { writeText } });
      renderSidebar(makeStore());
      // The copy action is the first row action; click it on the first row (c1).
      fireEvent.click(screen.getAllByRole('button', { name: t.chatCopyId })[0]);
      expect(writeText).toHaveBeenCalledWith('c1');
    });

    it('renames a chat inline on double-click + Enter', async () => {
      const store = makeStore();
      renderSidebar(store);
      fireEvent.doubleClick(screen.getByRole('button', { name: 'First chat' }));
      const input = await screen.findByRole('textbox', { name: t.chatRename });
      fireEvent.change(input, { target: { value: 'Renamed title' } });
      fireEvent.keyDown(input, { key: 'Enter' });
      await waitFor(() => expect(store.renameChat).toHaveBeenCalledWith('c1', 'Renamed title'));
    });

    it('shows a running indicator only for a chat the store reports as running', () => {
      const store = makeStore({
        runningChatIds: new Set(['c2']),
        isChatRunning: (id) => id === 'c2',
      });
      renderSidebar(store);
      expect(screen.queryByTestId('chat-running-c1')).not.toBeInTheDocument();
      expect(screen.getByTestId('chat-running-c2')).toBeInTheDocument();
    });

    // Regression (review Minor C): rename/delete are gated per ROW by that row's
    // running state, not by the active chat's streaming flag. A running row's
    // buttons disable; an idle row stays actionable even while another row runs.
    it('disables rename/delete only for the running row (per-row gating)', () => {
      // c1 (active) is running; c2 is idle. streaming stays false to prove the
      // gating keys off the per-row running state, not the store's streaming flag.
      const store = makeStore({ streaming: false, isChatRunning: (id) => id === 'c1' });
      renderSidebar(store);
      const renameButtons = screen.getAllByRole('button', { name: t.chatRename });
      const deleteButtons = screen.getAllByRole('button', { name: t.chatDelete });
      // Row c1 (running) is locked...
      expect(renameButtons[0]).toHaveAttribute('aria-disabled', 'true');
      expect(deleteButtons[0]).toHaveAttribute('aria-disabled', 'true');
      // ...while row c2 (idle) is still actionable.
      expect(renameButtons[1]).not.toBeDisabled();
      expect(deleteButtons[1]).not.toBeDisabled();
    });

    // The three row actions sit in an absolutely-positioned overlay above the row,
    // where they used to cover the chat title. They stay transparent (and
    // click-through) until the row is hovered or something inside it takes focus.
    //
    // jsdom never matches :hover, so the reveal itself is not assertable here —
    // this pins the resting state, which is the half that was broken.
    it('keeps the row actions transparent while the row is at rest', () => {
      renderSidebar(makeStore());
      const actions = screen.getAllByTestId('chat-row-actions')[0];
      expect(getComputedStyle(actions).opacity).toBe('0');
      expect(getComputedStyle(actions).pointerEvents).toBe('none');
    });

    // jsdom cannot enter :hover, so the assertion above would still pass if the
    // reveal selector were misspelled — leaving the actions invisible forever with
    // a green suite. This checks the emitted rules exist and turn the actions back
    // on, for the pointer case and the keyboard case.
    it('emits reveal rules for hover and focus-within', () => {
      renderSidebar(makeStore());
      const actionsClass = screen
        .getAllByTestId('chat-row-actions')[0]
        .className.split(' ')
        .find((name) => name.startsWith('op-chat-row-actions'));
      expect(actionsClass).toBeDefined();

      // Two traps to avoid. A substring check would also accept
      // `.op-chat-row-actions-typo`, which selects nothing — so match the class as
      // a whole token. And a comma-joined rule must be split into its individual
      // selectors, or one intact half vouches for a broken other half.
      const targetsActions = new RegExp(`\\.${actionsClass}(?![\\w-])`);
      const revealing = [...document.styleSheets]
        .flatMap((sheet) => [...sheet.cssRules])
        .filter((rule): rule is CSSStyleRule => rule instanceof CSSStyleRule)
        .filter((rule) => rule.style.opacity === '1')
        .flatMap((rule) => (rule.selectorText ?? '').split(','))
        .map((selector) => selector.trim())
        .filter((selector) => targetsActions.test(selector));

      expect(revealing.some((selector) => selector.includes(':hover'))).toBe(true);
      expect(revealing.some((selector) => selector.includes(':focus-within'))).toBe(true);

      // A pointer-less device never enters :hover, so the actions must be on
      // unconditionally there or they are unreachable.
      const touchFallback = [...document.styleSheets]
        .flatMap((sheet) => [...sheet.cssRules])
        .filter((rule): rule is CSSMediaRule => rule instanceof CSSMediaRule)
        .filter((rule) => rule.conditionText.replace(/\s/g, '').includes('hover:none'))
        .flatMap((rule) => [...rule.cssRules])
        .filter((rule): rule is CSSStyleRule => rule instanceof CSSStyleRule)
        .filter((rule) => rule.style.opacity === '1')
        .flatMap((rule) => (rule.selectorText ?? '').split(','))
        .map((selector) => selector.trim())
        .filter((selector) => targetsActions.test(selector));

      expect(touchFallback).not.toHaveLength(0);
    });

    // The icons are allowed to sit above the title, so the title fades out
    // underneath them. Same reasoning as the test above: jsdom cannot hover, but a
    // selector that stopped matching would silently bring the tangle back.
    it('emits a fade rule for the title under the revealed actions', () => {
      renderSidebar(makeStore());
      const titleClass = screen
        .getByText('First chat')
        .className.split(' ')
        .find((name) => name.startsWith('op-chat-row-title'));
      expect(titleClass).toBeDefined();

      const targetsTitle = new RegExp(`\\.${titleClass}(?![\\w-])`);
      const masking = [...document.styleSheets]
        .flatMap((sheet) => [...sheet.cssRules])
        .filter((rule): rule is CSSStyleRule => rule instanceof CSSStyleRule)
        .filter((rule) => rule.style.getPropertyValue('mask-image').includes('linear-gradient'))
        .flatMap((rule) => (rule.selectorText ?? '').split(','))
        .map((selector) => selector.trim())
        .filter((selector) => targetsTitle.test(selector));

      expect(masking.some((selector) => selector.includes(':hover'))).toBe(true);
      expect(masking.some((selector) => selector.includes(':focus-within'))).toBe(true);
    });

    it('collapses to a rail: hides the list and exposes an expand button', () => {
      const store = makeStore();
      renderSidebar(store, true);
      expect(screen.queryByText('First chat')).not.toBeInTheDocument();
      expect(screen.getByRole('button', { name: t.chatExpandList })).toBeInTheDocument();
    });

    it('invokes onToggleCollapse from the collapse toggle', () => {
      const store = makeStore();
      const { onToggle } = renderSidebar(store, false);
      fireEvent.click(screen.getByRole('button', { name: t.chatCollapseList }));
      expect(onToggle).toHaveBeenCalledTimes(1);
    });

    describe('project chats', () => {
      const projectStore = (overrides: Partial<ChatStore> = {}) =>
        makeStore({
          fileProjects: [
            { id: 'fp_1', name: 'Apollo', role: 'writer' },
            { id: 'fp_2', name: 'Borealis', role: 'reader' },
          ],
          chats: [
            { id: 'c1', title: 'Mine', created_at: '', updated_at: '2026-07-17T13:00:00Z' },
            {
              id: 'p1',
              title: 'Launch plan',
              created_at: '',
              updated_at: '2026-07-17T12:00:00Z',
              project_id: 'fp_1',
              shared: true,
              can_write: true,
              is_creator: false,
              creator_name: 'Wanda Writer',
            },
            {
              id: 'p2',
              title: 'Read me',
              created_at: '',
              updated_at: '2026-07-17T11:00:00Z',
              project_id: 'fp_2',
              shared: true,
              can_write: false,
              creator_name: '',
              former_member: true,
            },
          ],
          ...overrides,
        });

      it('lists shared project chats under the project in the sidebar', () => {
        renderSidebar(projectStore());
        const apollo = screen.getByTestId('chat-project-fp_1');
        expect(within(apollo).getByText('Apollo')).toBeInTheDocument();
        expect(within(apollo).getByText('Launch plan')).toBeInTheDocument();
        expect(
          within(apollo).getByText(
            `${t.chatSharedBadge} · ${t.chatProjectCreatorBy('Wanda Writer')}`,
          ),
        ).toBeInTheDocument();
        // The personal chat stays in the personal list, outside every project section.
        expect(within(apollo).queryByText('Mine')).toBeNull();
        expect(screen.getByText('Mine')).toBeInTheDocument();
      });

      it('marks a chat the caller can only read and takes its rename and delete away', () => {
        renderSidebar(projectStore());
        const borealis = screen.getByTestId('chat-project-fp_2');
        expect(
          within(borealis).getByText(`${t.chatReadOnlyBadge} · ${t.fileProjectChatFormerMember}`),
        ).toBeInTheDocument();
        const row = within(borealis).getByText('Read me').closest('li')!;
        expect(within(row).getByRole('button', { name: t.chatRename })).toHaveAttribute(
          'aria-disabled',
          'true',
        );
        expect(within(row).getByRole('button', { name: t.chatDelete })).toHaveAttribute(
          'aria-disabled',
          'true',
        );
        // A reader starts no chat in the project.
        expect(
          within(borealis).queryByRole('button', { name: new RegExp(t.chatProjectNewShared) }),
        ).toBeNull();
      });

      it('offers delete only to the creator of a project chat', () => {
        renderSidebar(projectStore());
        const row = within(screen.getByTestId('chat-project-fp_1'))
          .getByText('Launch plan')
          .closest('li')!;
        // A writer who did not create the chat cannot delete it.
        expect(within(row).getByRole('button', { name: t.chatDelete })).toHaveAttribute(
          'aria-disabled',
          'true',
        );
        cleanup();
        renderSidebar(
          projectStore({
            chats: [
              {
                id: 'p1',
                title: 'Launch plan',
                created_at: '',
                updated_at: '2026-07-17T12:00:00Z',
                project_id: 'fp_1',
                shared: true,
                can_write: true,
                is_creator: true,
              },
            ],
          }),
        );
        const own = screen.getByText('Launch plan').closest('li')!;
        expect(within(own).getByRole('button', { name: t.chatDelete })).not.toHaveAttribute(
          'aria-disabled',
          'true',
        );
      });

      it('starts a shared or a private chat in a project the caller writes in', () => {
        const store = projectStore();
        renderSidebar(store);
        fireEvent.click(screen.getByRole('button', { name: `${t.chatProjectNewShared} (Apollo)` }));
        expect(store.newProjectChat).toHaveBeenCalledWith('fp_1', true);
        fireEvent.click(
          screen.getByRole('button', { name: `${t.chatProjectNewPrivate} (Apollo)` }),
        );
        expect(store.newProjectChat).toHaveBeenCalledWith('fp_1', false);
      });

      it('re-reads the chat list and the projects when it opens', () => {
        const store = projectStore();
        renderSidebar(store);
        expect(store.refreshChats).toHaveBeenCalled();
        expect(store.refreshFileProjects).toHaveBeenCalled();
      });

      describe('order and collapsing', () => {
        afterEach(() => window.localStorage.clear());

        it('lists the projects before the chats without a project, below a divider', () => {
          renderSidebar(projectStore());
          const apollo = screen.getByTestId('chat-project-fp_1');
          const mine = screen.getByText('Mine');
          expect(
            apollo.compareDocumentPosition(mine) & Node.DOCUMENT_POSITION_FOLLOWING,
          ).toBeTruthy();
          const divider = screen.getByRole('separator');
          expect(
            divider.compareDocumentPosition(mine) & Node.DOCUMENT_POSITION_FOLLOWING,
          ).toBeTruthy();
          // The chats without a project carry no heading of their own any more.
          expect(screen.queryByText(/^(Meine Chats|My chats)$/)).toBeNull();
        });

        it('renders no divider without projects', () => {
          renderSidebar(makeStore());
          expect(screen.queryByRole('separator')).toBeNull();
        });

        it('renders no divider when every chat is in a project', () => {
          renderSidebar(
            projectStore({
              chats: projectStore().chats.filter((chat) => chat.project_id),
            }),
          );
          expect(screen.queryByRole('separator')).toBeNull();
        });

        it('collapses a project and remembers it across a reload', () => {
          renderSidebar(projectStore());
          const toggle = screen.getByRole('button', { name: 'Apollo' });
          expect(toggle).toHaveAttribute('aria-expanded', 'true');
          fireEvent.click(toggle);
          expect(toggle).toHaveAttribute('aria-expanded', 'false');
          expect(screen.queryByText('Launch plan')).toBeNull();
          expect(window.localStorage.getItem('op.chat.projectCollapsed.fp_1')).toBe('1');
          // The other project stays open.
          expect(screen.getByText('Read me')).toBeInTheDocument();

          cleanup();
          renderSidebar(projectStore());
          const again = screen.getByRole('button', { name: 'Apollo' });
          expect(again).toHaveAttribute('aria-expanded', 'false');
          expect(screen.queryByText('Launch plan')).toBeNull();
          fireEvent.click(again);
          expect(again).toHaveAttribute('aria-expanded', 'true');
          expect(screen.getByText('Launch plan')).toBeInTheDocument();
          expect(window.localStorage.getItem('op.chat.projectCollapsed.fp_1')).toBe('0');
        });

        it('still toggles when the browser refuses to store the state', () => {
          const setItem = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
            throw new Error('quota');
          });
          try {
            renderSidebar(projectStore());
            const toggle = screen.getByRole('button', { name: 'Apollo' });
            fireEvent.click(toggle);
            expect(toggle).toHaveAttribute('aria-expanded', 'false');
            expect(screen.queryByText('Launch plan')).toBeNull();
          } finally {
            setItem.mockRestore();
          }
        });

        it("shows a collapsed project's approval and running state on its heading", () => {
          window.localStorage.setItem('op.chat.projectCollapsed.fp_1', '1');
          const base = projectStore();
          renderSidebar(
            projectStore({
              chats: base.chats.map((chat) =>
                chat.id === 'p1' ? { ...chat, pending_approval: true } : chat,
              ),
              isChatRunning: (id: string) => id === 'p1',
            }),
          );
          const apollo = screen.getByTestId('chat-project-fp_1');
          expect(within(apollo).getByTestId('chat-project-approval-fp_1')).toBeInTheDocument();
          expect(within(apollo).getByTestId('chat-project-running-fp_1')).toBeInTheDocument();
          // Expanded, the rows carry the state themselves and the heading stays plain.
          fireEvent.click(within(apollo).getByRole('button', { name: 'Apollo' }));
          expect(within(apollo).queryByTestId('chat-project-approval-fp_1')).toBeNull();
          expect(within(apollo).queryByTestId('chat-project-running-fp_1')).toBeNull();
          expect(within(apollo).getByTestId('chat-approval-p1')).toBeInTheDocument();
        });

        it('opens a collapsed project when a new chat is started in it', () => {
          window.localStorage.setItem('op.chat.projectCollapsed.fp_1', '1');
          const store = projectStore();
          renderSidebar(store);
          const toggle = screen.getByRole('button', { name: 'Apollo' });
          expect(toggle).toHaveAttribute('aria-expanded', 'false');
          fireEvent.click(
            screen.getByRole('button', { name: `${t.chatProjectNewShared} (Apollo)` }),
          );
          expect(store.newProjectChat).toHaveBeenCalledWith('fp_1', true);
          expect(toggle).toHaveAttribute('aria-expanded', 'true');
          expect(window.localStorage.getItem('op.chat.projectCollapsed.fp_1')).toBe('0');
        });
      });
    });
  });
}
