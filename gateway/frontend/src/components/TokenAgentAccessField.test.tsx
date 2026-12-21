// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { AgentTemplateRef, VaultEntryRef } from '../api';
import { messages } from '../i18n';
import {
  TokenAgentAccessField,
  agentAccessDraftFromToken,
  agentAccessRequest,
  type AgentAccessDraft,
} from './TokenAgentAccessField';

afterEach(cleanup);

const tpl = (id: string, slug: string, name = slug): AgentTemplateRef => ({ id, slug, name });
const entry = (id: string, name: string, shared = false): VaultEntryRef => ({
  id,
  name,
  kind: 'secret',
  shared,
});

describe('agentAccessRequest / agentAccessDraftFromToken', () => {
  const draft = (access: AgentAccessDraft['access']): AgentAccessDraft => ({
    access,
    templateIds: ['agt_a'],
    vaultEntryIds: ['vlt_a'],
  });

  it('sends the template list only in the selected mode and the vault list unless none', () => {
    expect(agentAccessRequest(draft('none'))).toEqual({ agent_access: 'none' });
    expect(agentAccessRequest(draft('all'))).toEqual({
      agent_access: 'all',
      vault_entry_ids: ['vlt_a'],
    });
    expect(agentAccessRequest(draft('selected'))).toEqual({
      agent_access: 'selected',
      agent_template_ids: ['agt_a'],
      vault_entry_ids: ['vlt_a'],
    });
  });

  it('reads a token without the fields as none', () => {
    expect(agentAccessDraftFromToken({})).toEqual({
      access: 'none',
      templateIds: [],
      vaultEntryIds: [],
    });
  });
});

describe.each(['de', 'en'] as const)('TokenAgentAccessField [%s]', (locale) => {
  const t = messages[locale];

  function Harness({
    initial,
    loadTemplates,
    loadVaultEntries,
    onDraft,
  }: Readonly<{
    initial: AgentAccessDraft;
    loadTemplates: () => Promise<AgentTemplateRef[]>;
    loadVaultEntries: () => Promise<VaultEntryRef[]>;
    onDraft: (d: AgentAccessDraft) => void;
  }>) {
    const [draft, setDraft] = useState(initial);
    return (
      <TokenAgentAccessField
        t={t}
        idPrefix="tok"
        value={draft}
        onChange={(d) => {
          setDraft(d);
          onDraft(d);
        }}
        loadTemplates={loadTemplates}
        loadVaultEntries={loadVaultEntries}
        loadKey="me"
      />
    );
  }

  it('offers three options and shows the template picker only for selected', async () => {
    const loadTemplates = vi.fn(async () => [
      tpl('agt_a', 'alpha', 'Alpha'),
      tpl('agt_b', 'beta', 'Beta'),
    ]);
    const onDraft = vi.fn();
    render(
      <Harness
        initial={{ access: 'none', templateIds: [], vaultEntryIds: [] }}
        loadTemplates={loadTemplates}
        loadVaultEntries={async () => []}
        onDraft={onDraft}
      />,
    );
    expect(
      screen.queryByRole('combobox', { name: t.tokenAgentTemplatesLabel }),
    ).not.toBeInTheDocument();
    expect(
      screen.queryByRole('combobox', { name: t.tokenAgentVaultLabel }),
    ).not.toBeInTheDocument();

    fireEvent.mouseDown(screen.getByLabelText(t.tokenAgentAccessLabel));
    expect(await screen.findByRole('option', { name: t.tokenAgentAccessNone })).toBeInTheDocument();
    expect(screen.getByRole('option', { name: t.tokenAgentAccessAll })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('option', { name: t.tokenAgentAccessSelected }));
    expect(onDraft).toHaveBeenLastCalledWith({
      access: 'selected',
      templateIds: [],
      vaultEntryIds: [],
    });

    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.tokenAgentTemplatesLabel }));
    expect(await screen.findByRole('option', { name: 'Beta (beta)' })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('option', { name: 'Alpha (alpha)' }));
    expect(onDraft).toHaveBeenLastCalledWith({
      access: 'selected',
      templateIds: ['agt_a'],
      vaultEntryIds: [],
    });
  });

  it('does not load the templates unless selected, and no picker for all', async () => {
    const loadTemplates = vi.fn(async () => []);
    render(
      <Harness
        initial={{ access: 'all', templateIds: [], vaultEntryIds: [] }}
        loadTemplates={loadTemplates}
        loadVaultEntries={async () => []}
        onDraft={vi.fn()}
      />,
    );
    expect(
      await screen.findByRole('combobox', { name: t.tokenAgentVaultLabel }),
    ).toBeInTheDocument();
    expect(
      screen.queryByRole('combobox', { name: t.tokenAgentTemplatesLabel }),
    ).not.toBeInTheDocument();
    expect(loadTemplates).not.toHaveBeenCalled();
  });

  it('lists only the usable vault entries the server returns', async () => {
    const loadVaultEntries = vi.fn(async () => [
      entry('vlt_own', 'own-key'),
      entry('vlt_shared', 'team-key', true),
    ]);
    const onDraft = vi.fn();
    render(
      <Harness
        initial={{ access: 'all', templateIds: [], vaultEntryIds: [] }}
        loadTemplates={async () => []}
        loadVaultEntries={loadVaultEntries}
        onDraft={onDraft}
      />,
    );
    fireEvent.mouseDown(await screen.findByRole('combobox', { name: t.tokenAgentVaultLabel }));
    expect(await screen.findByRole('option', { name: 'own-key' })).toBeInTheDocument();
    expect(
      screen.getByRole('option', { name: `team-key (${t.tokenAgentVaultShared})` }),
    ).toBeInTheDocument();
    expect(screen.getAllByRole('option')).toHaveLength(2);
    fireEvent.click(screen.getByRole('option', { name: 'own-key' }));
    expect(onDraft).toHaveBeenLastCalledWith({
      access: 'all',
      templateIds: [],
      vaultEntryIds: ['vlt_own'],
    });
  });

  it('keeps a stored id that is no longer usable and says so', async () => {
    render(
      <Harness
        initial={{ access: 'selected', templateIds: ['agt_gone'], vaultEntryIds: ['vlt_gone'] }}
        loadTemplates={async () => [tpl('agt_a', 'alpha')]}
        loadVaultEntries={async () => []}
        onDraft={vi.fn()}
      />,
    );
    expect(await screen.findByText(`agt_gone · ${t.tokenAgentNoLongerUsable}`)).toBeInTheDocument();
    expect(await screen.findByText(`vlt_gone · ${t.tokenAgentNoLongerUsable}`)).toBeInTheDocument();
    expect(
      agentAccessRequest({
        access: 'selected',
        templateIds: ['agt_gone'],
        vaultEntryIds: ['vlt_gone'],
      }),
    ).toEqual({
      agent_access: 'selected',
      agent_template_ids: ['agt_gone'],
      vault_entry_ids: ['vlt_gone'],
    });
  });

  it('says when the owner has no vault entry', async () => {
    render(
      <Harness
        initial={{ access: 'all', templateIds: [], vaultEntryIds: [] }}
        loadTemplates={async () => []}
        loadVaultEntries={async () => []}
        onDraft={vi.fn()}
      />,
    );
    await waitFor(() => expect(screen.getByText(t.tokenAgentVaultNone)).toBeInTheDocument());
  });
});
