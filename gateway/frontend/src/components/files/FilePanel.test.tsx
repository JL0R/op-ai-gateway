// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { FilePanel, type FilePanelApi } from './FilePanel';
import { makeFilesApi, node } from './testApi';
import { ToastProvider } from '../shared/ToastProvider';
import { messages, type Locale } from '../../i18n';
import { PortalApiError } from '../../api';

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function setup(api: FilePanelApi, opts: { vision?: boolean; chatId?: string | null } = {}) {
    const onAttachText = vi.fn();
    const onAttachImage = vi.fn();
    render(
      <ToastProvider>
        <FilePanel
          t={t}
          api={api}
          chatId={opts.chatId ?? null}
          attachEnabled
          visionCapable={opts.vision ?? false}
          onAttachText={onAttachText}
          onAttachImage={onAttachImage}
        />
      </ToastProvider>,
    );
    return { onAttachText, onAttachImage };
  }

  afterEach(cleanup);

  describe(`FilePanel [${locale}]`, () => {
    it('shows the roots and lazily lists a folder', async () => {
      const api = makeFilesApi();
      setup(api);
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      expect(await screen.findByRole('button', { name: 'docs' })).toBeInTheDocument();
      expect(api.listFiles).toHaveBeenCalledWith('/me', { depth: 1 });
      expect(api.listFiles).toHaveBeenCalledTimes(1);
      expect(screen.getByRole('button', { name: '/chat' })).toBeInTheDocument();
    });

    it('passes the chat to the chat-bound calls', async () => {
      const api = makeFilesApi();
      setup(api, { chatId: 'chat_1' });
      fireEvent.click(await screen.findByRole('button', { name: '/chat' }));
      await waitFor(() =>
        expect(api.listFiles).toHaveBeenCalledWith('/chat', { depth: 1, chatId: 'chat_1' }),
      );
      expect(api.listRoots).toHaveBeenCalledWith('chat_1');
    });

    it('uploads a dropped file into the folder', async () => {
      const api = makeFilesApi();
      setup(api);
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      const docs = await screen.findByRole('button', { name: 'docs' });
      const file = new File(['hi'], 'x.txt', { type: 'text/plain' });
      fireEvent.drop(docs, { dataTransfer: { files: [file] } });
      await waitFor(() =>
        expect(api.uploadFile).toHaveBeenCalledWith('/me/docs/x.txt', file, { baseVersion: '' }),
      );
    });

    it('shows the localized error and keeps the file when the name exists', async () => {
      const api = makeFilesApi({
        uploadFile: vi.fn(async () => {
          throw new PortalApiError(409, 'files.exists', 'exists');
        }),
      });
      setup(api);
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      const docs = await screen.findByRole('button', { name: 'docs' });
      fireEvent.drop(docs, { dataTransfer: { files: [new File(['hi'], 'b.txt')] } });
      expect(await screen.findByText(new RegExp(t.errorFilesExists))).toBeInTheDocument();
    });

    it('attaches a text file as a text part', async () => {
      const api = makeFilesApi();
      const { onAttachText } = setup(api);
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      fireEvent.click(await screen.findByRole('button', { name: 'a.md' }));
      fireEvent.click(await screen.findByRole('button', { name: t.filesPanelAttach }));
      await waitFor(() => expect(onAttachText).toHaveBeenCalled());
      const text = onAttachText.mock.calls[0][0] as string;
      expect(text.startsWith('File /me/a.md (version v1):')).toBe(true);
      expect(text).toContain('```\nhello\n```');
    });

    it('attaches a note for a file that is too large to inline', async () => {
      const api = makeFilesApi({
        listFiles: vi.fn(async () => [node('/me/big.bin', 'file', { size: 2 * 1024 * 1024 })]),
      });
      const { onAttachText } = setup(api);
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      fireEvent.click(await screen.findByRole('button', { name: 'big.bin' }));
      fireEvent.click(await screen.findByRole('button', { name: t.filesPanelAttach }));
      await waitFor(() =>
        expect(onAttachText).toHaveBeenCalledWith(
          'Attached file /me/big.bin (2.00 MiB); use the files tools to read it.',
        ),
      );
      expect(api.readText).not.toHaveBeenCalled();
    });

    it('attaches an image as an image only when the model has vision', async () => {
      const png = [node('/me/p.png', 'file', { size: 100 })];
      const withVision = makeFilesApi({ listFiles: vi.fn(async () => png) });
      const first = setup(withVision, { vision: true });
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      fireEvent.click(await screen.findByRole('button', { name: 'p.png' }));
      fireEvent.click(await screen.findByRole('button', { name: t.filesPanelAttach }));
      await waitFor(() => expect(first.onAttachImage).toHaveBeenCalled());
      expect((first.onAttachImage.mock.calls[0][0] as File).name).toBe('p.png');
      cleanup();

      const noVision = makeFilesApi({ listFiles: vi.fn(async () => png) });
      const second = setup(noVision, { vision: false });
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      fireEvent.click(await screen.findByRole('button', { name: 'p.png' }));
      fireEvent.click(await screen.findByRole('button', { name: t.filesPanelAttach }));
      await waitFor(() => expect(second.onAttachText).toHaveBeenCalled());
      expect(second.onAttachImage).not.toHaveBeenCalled();
      expect(noVision.readBlob).not.toHaveBeenCalled();
    });

    it('deletes a file with its version as the base', async () => {
      const api = makeFilesApi();
      setup(api);
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      fireEvent.click(await screen.findByRole('button', { name: 'a.md' }));
      fireEvent.click(screen.getByRole('button', { name: t.filesPanelDelete }));
      const dialog = await screen.findByRole('dialog');
      fireEvent.click(
        // the confirm button of the dialog, not the toolbar's
        Array.from(dialog.querySelectorAll('button')).find(
          (b) => b.textContent === t.filesPanelDelete,
        )!,
      );
      await waitFor(() =>
        expect(api.deleteFile).toHaveBeenCalledWith('/me/a.md', { baseVersion: 'v1' }),
      );
    });

    it('creates a folder and renames a file', async () => {
      const api = makeFilesApi();
      setup(api);
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      fireEvent.click(screen.getByRole('button', { name: t.filesPanelNewFolder }));
      fireEvent.change(await screen.findByLabelText(t.filesPanelNameLabel), {
        target: { value: 'new' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(api.makeDir).toHaveBeenCalledWith('/me/new', {}));

      fireEvent.click(await screen.findByRole('button', { name: 'a.md' }));
      fireEvent.click(screen.getByRole('button', { name: t.filesPanelRename }));
      fireEvent.change(await screen.findByLabelText(t.filesPanelNameLabel), {
        target: { value: 'c.md' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.save }));
      await waitFor(() => expect(api.moveFile).toHaveBeenCalledWith('/me/a.md', '/me/c.md', {}));
    });

    it('deletes with the version a save produced', async () => {
      const api = makeFilesApi({
        uploadFile: vi.fn(async (path: string) => ({
          node: node(path, 'file', { version: 'v2' }),
          conflict_path: '',
        })),
      });
      setup(api);
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      fireEvent.click(await screen.findByRole('button', { name: 'a.md' }));
      fireEvent.change(await screen.findByLabelText(t.filesEditorTextLabel), {
        target: { value: 'changed' },
      });
      fireEvent.click(screen.getByRole('button', { name: t.filesEditorSave }));
      await waitFor(() => expect(api.uploadFile).toHaveBeenCalled());
      await waitFor(() => expect(api.listFiles).toHaveBeenCalledTimes(2));
      fireEvent.click(screen.getByRole('button', { name: t.filesPanelDelete }));
      const dialog = await screen.findByRole('dialog');
      fireEvent.click(
        Array.from(dialog.querySelectorAll('button')).find(
          (b) => b.textContent === t.filesPanelDelete,
        )!,
      );
      await waitFor(() =>
        expect(api.deleteFile).toHaveBeenCalledWith('/me/a.md', { baseVersion: 'v2' }),
      );
    });

    it('uploads a file dropped on a file row into its folder', async () => {
      const api = makeFilesApi();
      setup(api);
      fireEvent.click(await screen.findByRole('button', { name: '/me' }));
      fireEvent.click(await screen.findByRole('button', { name: 'docs' }));
      const row = await screen.findByRole('button', { name: 'b.txt' });
      const file = new File(['hi'], 'x.txt', { type: 'text/plain' });
      const event = new Event('drop', { bubbles: true, cancelable: true });
      Object.defineProperty(event, 'dataTransfer', { value: { files: [file] } });
      row.dispatchEvent(event);
      expect(event.defaultPrevented).toBe(true);
      await waitFor(() =>
        expect(api.uploadFile).toHaveBeenCalledWith('/me/docs/x.txt', file, { baseVersion: '' }),
      );
    });
  });
}
