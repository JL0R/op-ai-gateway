// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';
import { messages } from '../i18n';
import { ToolResultFiles } from './ToolResultFiles';

afterEach(cleanup);

const t = messages.en;

describe('tool result files', () => {
  it('plays an audio file of an inline type next to its chip, without a second download', () => {
    render(
      <ToolResultFiles
        t={t}
        files={[
          {
            type: 'file',
            file: {
              url: 'data:audio/mpeg;base64,SUQz',
              name: 'clip.mp3',
              mime_type: 'audio/mpeg',
              size: 3,
            },
          },
        ]}
      />,
    );
    const player = screen.getByLabelText(t.chatToolAudio);
    expect(player.tagName).toBe('AUDIO');
    expect(player).toHaveAttribute('src', 'data:audio/mpeg;base64,SUQz');
    // The chip's download is the one download.
    expect(screen.getAllByRole('button', { name: t.chatToolFileDownload })).toHaveLength(1);
    expect(screen.queryByRole('button', { name: t.chatDownloadAudio })).not.toBeInTheDocument();
  });

  it('offers no player for a type the chat does not serve inline', () => {
    render(
      <ToolResultFiles
        t={t}
        files={[
          {
            type: 'file',
            file: { url: '/api/portal/chat-blobs/blob_1', mime_type: 'application/pdf' },
          },
          { type: 'file', file: { url: '/api/portal/chat-blobs/blob_2', mime_type: 'audio/flac' } },
        ]}
      />,
    );
    expect(screen.queryByLabelText(t.chatToolAudio)).not.toBeInTheDocument();
    expect(screen.getAllByRole('button', { name: t.chatToolFileDownload })).toHaveLength(2);
  });
});
