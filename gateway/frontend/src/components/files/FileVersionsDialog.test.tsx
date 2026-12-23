// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { FileVersionsDialog } from './FileVersionsDialog';
import { makeFilesApi } from './testApi';
import { ToastProvider } from '../shared/ToastProvider';
import { messages, type Locale } from '../../i18n';

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];
  afterEach(cleanup);

  describe(`FileVersionsDialog [${locale}]`, () => {
    it('restores a folder from a snapshot', async () => {
      const api = makeFilesApi({
        listSnapshots: vi.fn(async () => [
          { seq: 3, time: '2026-12-23T10:00:00Z' },
          { seq: 7, time: '2026-12-24T10:00:00Z' },
        ]),
      });
      const onRestored = vi.fn();
      render(
        <ToastProvider>
          <FileVersionsDialog
            t={t}
            api={api}
            chatId={null}
            path="/me/docs"
            rootPath="/me"
            isDir
            onClose={() => {}}
            onRestored={onRestored}
          />
        </ToastProvider>,
      );
      const select = await screen.findByLabelText(t.filesSnapshotLabel);
      await waitFor(() => expect(api.listSnapshots).toHaveBeenCalledWith('/me', {}));
      fireEvent.change(select, { target: { value: '7' } });
      fireEvent.click(screen.getByRole('button', { name: t.filesPanelRestore }));
      await waitFor(() =>
        expect(api.restoreFiles).toHaveBeenCalledWith({ path: '/me/docs', seq: 7, to: '' }),
      );
      expect(onRestored).toHaveBeenCalled();
    });

    it('lists the versions of a file and restores one', async () => {
      const api = makeFilesApi({
        listVersions: vi.fn(async () => [
          {
            version: 'v1',
            seq: 5,
            time: '2026-12-24T10:00:00Z',
            size: 12,
            writer: 'alice',
            deleted: false,
          },
        ]),
      });
      render(
        <ToastProvider>
          <FileVersionsDialog
            t={t}
            api={api}
            chatId="chat_1"
            path="/me/a.md"
            rootPath="/me"
            isDir={false}
            onClose={() => {}}
            onRestored={() => {}}
          />
        </ToastProvider>,
      );
      expect(await screen.findByText(/alice/)).toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: t.filesPanelRestore }));
      await waitFor(() =>
        expect(api.restoreFiles).toHaveBeenCalledWith({
          path: '/me/a.md',
          seq: 5,
          to: '',
          chatId: 'chat_1',
        }),
      );
    });
  });
}
