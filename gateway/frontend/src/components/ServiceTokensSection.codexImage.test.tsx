// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { ModelOption, ModelServerRow, PortalService, ServiceTokenDTO } from '../api';
import { messages } from '../i18n';
import { ToastProvider } from './shared/ToastProvider';
import { ServiceTokensSection } from './ServiceTokensSection';

afterEach(cleanup);

const stored = {
  id: 'tok1',
  service_id: 'svc1',
  name: 'Svc token',
  secret_prefix: 'svctok_a',
  status: 'active',
  scopes: ['llm:invoke'],
  expires_at: null,
  last_used_at: null,
  created_at: '2026-12-23T00:00:00Z',
  model_override: '',
  log_communication: false,
  secret: false,
  codex_image_target: 'auto',
  codex_image_target_active: true,
} as ServiceTokenDTO;

describe.each(['de', 'en'] as const)('ServiceTokensSection Codex image target [%s]', (locale) => {
  const t = messages[locale];

  it('sends the chosen image mapping on an update', async () => {
    const api = {
      serviceTokens: vi.fn(async () => ({ data: [stored] })),
      createServiceToken: vi.fn(),
      deleteServiceToken: vi.fn(),
      rotateServiceToken: vi.fn(),
      updateServiceToken: vi.fn(async (_s: string, _t: string, body: object) => ({
        ...stored,
        ...body,
      })),
      usableVendorAccounts: vi.fn(async () => ({ data: [] })),
      modelServers: vi.fn(async () => [
        {
          server_id: 's1',
          server_name: 'GPU box',
          application_id: 'a1',
          mapping_id: 'map1',
          capabilities: [{ capability: 'image', verdict: 'yes', source: 'x', checked_at: '' }],
        } as unknown as ModelServerRow,
      ]),
    };
    const models: ModelOption[] = [
      { id: 'sd-turbo', display_name: 'sd-turbo', flavors: [], loading_on_count: 0, image: true },
    ];
    render(
      <ToastProvider>
        <ServiceTokensSection
          t={t}
          api={api as never}
          service={{ id: 'svc1' } as PortalService}
          models={models}
        />
      </ToastProvider>,
    );
    await screen.findByText('Svc token');
    fireEvent.click(screen.getByRole('button', { name: t.tokenActionEdit }));
    const dialog = within(screen.getByRole('dialog'));
    fireEvent.mouseDown(await dialog.findByLabelText(t.tokenCodexImageLabel));
    fireEvent.click(await screen.findByRole('option', { name: 'sd-turbo (GPU box)' }));
    fireEvent.click(dialog.getByRole('button', { name: t.tokenActionSave }));
    await waitFor(() => expect(api.updateServiceToken).toHaveBeenCalledTimes(1));
    expect(api.updateServiceToken.mock.calls[0][2]).toMatchObject({
      codex_image_target: 'mapping:map1',
    });
  });
});
