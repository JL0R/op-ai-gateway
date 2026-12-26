// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { FileEditor, type FileEditorApi } from './FileEditor';
import { makeFilesApi, node } from './testApi';
import { ToastProvider } from '../shared/ToastProvider';
import { messages, type Locale } from '../../i18n';

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function setup(api: FileEditorApi, file = node('/me/a.md', 'file'), writable = true) {
    const onSaved = vi.fn();
    render(
      <ToastProvider>
        <FileEditor
          t={t}
          api={api}
          chatId={null}
          node={file}
          writable={writable}
          onSaved={onSaved}
        />
      </ToastProvider>,
    );
    return { onSaved };
  }

  afterEach(cleanup);

  describe(`FileEditor [${locale}]`, () => {
    it('saves with the loaded version and then with the returned one', async () => {
      const uploadFile = vi
        .fn()
        .mockResolvedValueOnce({
          node: node('/me/a.md', 'file', { version: 'v2' }),
          conflict_path: '',
        })
        .mockResolvedValueOnce({
          node: node('/me/a.md', 'file', { version: 'v3' }),
          conflict_path: '',
        });
      const api = makeFilesApi({ uploadFile });
      const { onSaved } = setup(api);
      const box = await screen.findByLabelText(t.filesEditorTextLabel);
      fireEvent.change(box, { target: { value: 'one' } });
      fireEvent.click(screen.getByRole('button', { name: t.filesEditorSave }));
      await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1));
      expect(uploadFile.mock.calls[0][2]).toEqual({ baseVersion: 'v1' });
      fireEvent.change(box, { target: { value: 'two' } });
      fireEvent.click(screen.getByRole('button', { name: t.filesEditorSave }));
      await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(2));
      expect(uploadFile.mock.calls[1][2]).toEqual({ baseVersion: 'v2' });
    });

    it('reports a conflict naming both files and shows the file again', async () => {
      const readText = vi
        .fn()
        .mockResolvedValueOnce({ text: 'mine', version: 'v1' })
        .mockResolvedValueOnce({ text: 'theirs', version: 'v9' });
      const copy = '/me/a (conflict me 2026-12-24 100000 UTC).md';
      const api = makeFilesApi({
        readText,
        uploadFile: vi.fn(async () => ({ node: node('/me/a.md', 'file'), conflict_path: copy })),
      });
      setup(api);
      const box = await screen.findByLabelText(t.filesEditorTextLabel);
      fireEvent.change(box, { target: { value: 'edited' } });
      fireEvent.click(screen.getByRole('button', { name: t.filesEditorSave }));
      const toast = await screen.findByText(t.filesEditorConflict('/me/a.md', copy));
      expect(toast.textContent).toContain('/me/a.md');
      expect(toast.textContent).toContain(copy);
      await waitFor(() =>
        expect((screen.getByLabelText(t.filesEditorTextLabel) as HTMLTextAreaElement).value).toBe(
          'theirs',
        ),
      );
    });

    it('shows an image in place and refuses a large file', async () => {
      const api = makeFilesApi();
      setup(api, node('/me/p.png', 'file'));
      const img = await screen.findByRole('img');
      expect(img.getAttribute('src')).toContain('/api/portal/files/content');
      expect(api.readText).not.toHaveBeenCalled();
      cleanup();
      setup(makeFilesApi(), node('/me/big.txt', 'file', { size: 2 * 1024 * 1024 }));
      expect(await screen.findByText(t.filesEditorTooLarge)).toBeInTheDocument();
    });

    it('has no save button in a read-only root', async () => {
      setup(makeFilesApi(), node('/me/a.md', 'file'), false);
      await screen.findByLabelText(t.filesEditorTextLabel);
      expect(screen.queryByRole('button', { name: t.filesEditorSave })).toBeNull();
    });
  });
}
