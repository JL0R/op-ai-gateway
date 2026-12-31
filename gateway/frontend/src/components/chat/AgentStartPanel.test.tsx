// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { configure, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import type { AgentTemplateRef, ModelOption, PortalToken } from '../../api';
import { messages } from '../../i18n';
import { AgentStartPanel } from './AgentStartPanel';

// Under full-suite load the default 1 s wait is too tight for a fetch plus a menu transition.
configure({ asyncUtilTimeout: 5000 });

const t = messages.en;

const template: AgentTemplateRef = {
  id: 'agt_1',
  slug: 'codex',
  name: 'Codex',
  repo_user_editable: true,
};

const token = (over: Partial<PortalToken>) =>
  ({
    id: 'tok_1',
    name: 'Alpha',
    status: 'active',
    agent_access: 'all',
    ...over,
  }) as PortalToken;

const model = (id: string) => ({ id, display_name: id, flavors: ['openai'] }) as ModelOption;

function renderPanel(
  fetchModels: (id: string) => Promise<ModelOption[]>,
  over: { tokens?: PortalToken[]; template?: AgentTemplateRef } = {},
) {
  const onStart = vi.fn();
  render(
    <AgentStartPanel
      t={t}
      template={over.template ?? template}
      tokens={over.tokens ?? [token({}), token({ id: 'tok_2', name: 'Beta' })]}
      loadVaultEntries={() => Promise.resolve([])}
      fetchModels={fetchModels}
      onStart={onStart}
    />,
  );
  return onStart;
}

// Query a select by role and name: getByLabelText also matches the open MUI listbox, whose
// aria-labelledby points at the same label, and then finds two elements.
const select = (label: string) => screen.getByRole('combobox', { name: new RegExp(label) });

// Pick an option and wait until the menu has closed, so the next query sees one element.
async function pickFrom(label: string, name: string) {
  fireEvent.mouseDown(select(label));
  const listbox = await screen.findByRole('listbox');
  fireEvent.click(await within(listbox).findByRole('option', { name }));
  await waitFor(() => expect(screen.queryByRole('listbox')).not.toBeInTheDocument());
}

const pickToken = (name: string) => pickFrom(t.agentStartParentToken, name);
const pickModel = (name: string) => pickFrom(t.agentStartModel, name);

function submit() {
  fireEvent.change(screen.getByLabelText(t.agentStartPromptLabel), { target: { value: 'go' } });
  fireEvent.click(screen.getByRole('button', { name: t.agentStartButton }));
}

describe('agent start panel model select', () => {
  it('has the German and English labels', () => {
    expect(messages.de.agentStartModel).toBe('Modell');
    expect(messages.en.agentStartModel).toBe('Model');
    expect(messages.de.agentStartModelAgentDefault).toBe('Standard des Agenten');
    expect(messages.en.agentStartModelAgentDefault).toBe('Agent default');
  });

  it('comes after the token select and lists the chosen token models', async () => {
    const fetchModels = vi.fn().mockResolvedValue([model('gpt-a'), model('gpt-b')]);
    renderPanel(fetchModels);
    const tokenField = select(t.agentStartParentToken);
    const modelField = select(t.agentStartModel);
    expect(
      tokenField.compareDocumentPosition(modelField) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(fetchModels).not.toHaveBeenCalled();
    await pickToken('Alpha');
    await waitFor(() => expect(fetchModels).toHaveBeenCalledWith('tok_1'));
    fireEvent.mouseDown(modelField);
    expect(await screen.findByRole('option', { name: 'gpt-a' })).toBeInTheDocument();
    expect(screen.getByRole('option', { name: 'gpt-b' })).toBeInTheDocument();
    expect(screen.getByRole('option', { name: t.agentStartModelAgentDefault })).toBeInTheDocument();
  });

  it('reloads when the token changes and drops a pick the new list lacks', async () => {
    const fetchModels = vi.fn((id: string) =>
      Promise.resolve(id === 'tok_1' ? [model('gpt-a'), model('gpt-b')] : [model('gpt-b')]),
    );
    const onStart = renderPanel(fetchModels);
    await pickToken('Alpha');
    await waitFor(() => expect(fetchModels).toHaveBeenCalledWith('tok_1'));
    await pickModel('gpt-a');
    await pickToken('Beta');
    await waitFor(() => expect(fetchModels).toHaveBeenCalledWith('tok_2'));
    await waitFor(() =>
      expect(select(t.agentStartModel)).toHaveTextContent(t.agentStartModelAgentDefault),
    );
    submit();
    expect(onStart).toHaveBeenCalledTimes(1);
    expect(onStart.mock.calls[0][1]).not.toHaveProperty('model');
  });

  it('ignores a slow earlier fetch that lands after a newer one', async () => {
    let resolveFirst: (rows: ModelOption[]) => void = () => {};
    const fetchModels = vi.fn((id: string) =>
      id === 'tok_1'
        ? new Promise<ModelOption[]>((res) => {
            resolveFirst = res;
          })
        : Promise.resolve([model('gpt-b')]),
    );
    renderPanel(fetchModels);
    await pickToken('Alpha');
    await pickToken('Beta');
    await waitFor(() => expect(fetchModels).toHaveBeenCalledWith('tok_2'));
    resolveFirst([model('stale-model')]);
    fireEvent.mouseDown(select(t.agentStartModel));
    expect(await screen.findByRole('option', { name: 'gpt-b' })).toBeInTheDocument();
    expect(screen.queryByRole('option', { name: 'stale-model' })).not.toBeInTheDocument();
  });

  it('labels an alias row with its offered and original name, as the chat picker does', async () => {
    const alias = { ...model('fast'), display_name: 'Same name', original_model_id: 'gpt-a' };
    const plain = { ...model('gpt-b'), display_name: 'Same name' };
    renderPanel(vi.fn().mockResolvedValue([alias, plain]));
    await pickToken('Alpha');
    fireEvent.mouseDown(select(t.agentStartModel));
    expect(await screen.findByRole('option', { name: 'fast (gpt-a)' })).toBeInTheDocument();
    expect(screen.getByRole('option', { name: 'Same name' })).toBeInTheDocument();
  });

  it('preselects the template default model when listed, else the agent default', async () => {
    const fetchModels = vi.fn().mockResolvedValue([model('gpt-a'), model('gpt-b')]);
    const onStart = renderPanel(fetchModels, { template: { ...template, default_model: 'gpt-b' } });
    await pickToken('Alpha');
    await waitFor(() => expect(select(t.agentStartModel)).toHaveTextContent('gpt-b'));
    submit();
    expect(onStart.mock.calls[0][1]).toMatchObject({ model: 'gpt-b' });
  });

  it('shows the agent default when the template default is not listed', async () => {
    const fetchModels = vi.fn().mockResolvedValue([model('gpt-a')]);
    const onStart = renderPanel(fetchModels, { template: { ...template, default_model: 'gone' } });
    await pickToken('Alpha');
    await waitFor(() => expect(fetchModels).toHaveBeenCalled());
    await waitFor(() =>
      expect(select(t.agentStartModel)).toHaveTextContent(t.agentStartModelAgentDefault),
    );
    submit();
    expect(onStart.mock.calls[0][1]).not.toHaveProperty('model');
  });

  it('sends model only when one is picked', async () => {
    const fetchModels = vi.fn().mockResolvedValue([model('gpt-a')]);
    const onStart = renderPanel(fetchModels);
    await pickToken('Alpha');
    await waitFor(() => expect(fetchModels).toHaveBeenCalled());
    await pickModel('gpt-a');
    submit();
    expect(onStart.mock.calls[0][1]).toMatchObject({ tokenId: 'tok_1', model: 'gpt-a' });
  });

  it('keeps the agent default usable when the fetch fails', async () => {
    const fetchModels = vi.fn().mockRejectedValue(new Error('boom'));
    const onStart = renderPanel(fetchModels);
    await pickToken('Alpha');
    await waitFor(() => expect(fetchModels).toHaveBeenCalled());
    submit();
    expect(onStart).toHaveBeenCalledTimes(1);
    expect(onStart.mock.calls[0][1]).not.toHaveProperty('model');
  });

  it('offers only the agent default for a token with a server override', async () => {
    const fetchModels = vi.fn().mockResolvedValue([model('gpt-a')]);
    renderPanel(fetchModels, { tokens: [token({ server_override: 'srv_1' })] });
    await pickToken('Alpha');
    fireEvent.mouseDown(select(t.agentStartModel));
    const options = await screen.findAllByRole('option');
    expect(options.map((o) => o.textContent)).toEqual([t.agentStartModelAgentDefault]);
    expect(fetchModels).not.toHaveBeenCalled();
  });
});
