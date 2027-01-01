// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { messages } from '../../i18n';
import { ServerLabelText } from './ServerLabelText';

const t = messages.de;
const base = { server_name: '', host: '', provider: 'vendor_openai' };

describe('ServerLabelText', () => {
  it('renders a deleted account muted with the deleted suffix and a tooltip', () => {
    render(
      <ServerLabelText
        t={t}
        row={{
          ...base,
          account_id: 'va_0123456789abcdef0123456789abcdef',
          account_name: 'Team key',
          account_deleted: true,
          account_deleted_at: '2026-12-31T10:00:00Z',
        }}
      />,
    );
    const el = screen.getByText(/Team key/);
    expect(el.textContent).toBe(`${t.vendorOpenAI} · Team key · gelöscht`);
    expect(el.getAttribute('title')).toContain('Dieser Anbieter wurde gelöscht');
    expect(el.tagName).toBe('SPAN');
    expect(getComputedStyle(el).color).not.toBe('');
  });

  it('renders a live row as plain text', () => {
    const { container } = render(
      <ServerLabelText t={t} row={{ ...base, account_id: 'va_x', account_name: 'Team key' }} />,
    );
    expect(container.innerHTML).toBe(`${t.vendorOpenAI} · Team key`);
  });
});
