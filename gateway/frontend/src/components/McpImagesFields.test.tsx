// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { useState } from 'react';
import { afterEach, describe, expect, it } from 'vitest';
import type { ModelOption } from '../api';
import { messages } from '../i18n';
import { McpImagesFields, mcpImageWarningText, type ImagesDraft } from './McpImagesFields';

afterEach(cleanup);

const t = messages.en;
const listing = [
  { id: 'sd', image: true, image_edit: true },
  { id: 'flux', image: true, image_edit: false },
  { id: 'chat', image: false },
] as ModelOption[];

function Harness({
  initial,
  models = listing,
}: Readonly<{ initial: ImagesDraft; models?: ModelOption[] | null }>) {
  const [draft, setDraft] = useState(initial);
  return <McpImagesFields t={t} draft={draft} onChange={setDraft} listing={models} />;
}

const modelsInput = () => screen.getByLabelText(t.mcpImagesModelsLabel) as HTMLInputElement;
const defaultInput = () => screen.getByLabelText(t.mcpImagesDefaultModelLabel) as HTMLInputElement;

function optionTexts(): string[] {
  return screen.getAllByRole('option').map((o) => o.textContent ?? '');
}

describe('McpImagesFields', () => {
  it('offers only image models, with what each can do', () => {
    render(<Harness initial={{ models: [], defaultModel: '' }} />);
    fireEvent.mouseDown(modelsInput());
    const options = screen.getAllByRole('option');
    expect(options).toHaveLength(2);
    expect(within(options[0]).getByText('sd')).toBeInTheDocument();
    expect(within(options[0]).getByText(t.mcpImagesModelCanEdit)).toBeInTheDocument();
    expect(within(options[1]).getByText('flux')).toBeInTheDocument();
    expect(within(options[1]).getByText(t.mcpImagesModelGenerateOnly)).toBeInTheDocument();
  });

  it('adds a typed id as a chip and warns when it is unknown', () => {
    render(<Harness initial={{ models: [], defaultModel: '' }} />);
    fireEvent.change(modelsInput(), { target: { value: 'vendor/x' } });
    fireEvent.keyDown(modelsInput(), { key: 'Enter' });
    expect(screen.getByText('vendor/x')).toBeInTheDocument();
    expect(screen.getByText(new RegExp(t.mcpImageWarningUnknown))).toBeInTheDocument();
  });

  it('warns when the chosen default cannot edit', () => {
    render(<Harness initial={{ models: [], defaultModel: '' }} />);
    fireEvent.mouseDown(defaultInput());
    fireEvent.click(screen.getByRole('option', { name: new RegExp('flux') }));
    expect(screen.getByText(new RegExp(t.mcpImageWarningDefaultNoEdit))).toBeInTheDocument();
  });

  it('flags a default that is not among the listed models', () => {
    render(<Harness initial={{ models: ['sd'], defaultModel: 'flux' }} />);
    expect(screen.getByText(t.mcpImagesDefaultNotInList)).toBeInTheDocument();
    expect(defaultInput()).toHaveAttribute('aria-invalid', 'true');
  });

  it('does not flag a default that is in the list', () => {
    render(<Harness initial={{ models: ['sd'], defaultModel: 'sd' }} />);
    expect(screen.queryByText(t.mcpImagesDefaultNotInList)).not.toBeInTheDocument();
    expect(defaultInput()).not.toHaveAttribute('aria-invalid', 'true');
  });

  it('works as free input without a listing and shows no warnings', () => {
    render(<Harness initial={{ models: [], defaultModel: '' }} models={null} />);
    fireEvent.change(modelsInput(), { target: { value: 'vendor/x' } });
    fireEvent.keyDown(modelsInput(), { key: 'Enter' });
    expect(screen.getByText('vendor/x')).toBeInTheDocument();
    expect(screen.queryByText(new RegExp(t.mcpImageWarningUnknown))).not.toBeInTheDocument();
    fireEvent.mouseDown(modelsInput());
    expect(screen.queryAllByRole('option')).toHaveLength(0);
  });

  it('offers the selected models as default options, else all image models', () => {
    const { unmount } = render(<Harness initial={{ models: ['sd'], defaultModel: '' }} />);
    fireEvent.mouseDown(defaultInput());
    expect(optionTexts()).toHaveLength(1);
    expect(optionTexts()[0]).toContain('sd');
    unmount();
    render(<Harness initial={{ models: [], defaultModel: '' }} />);
    fireEvent.mouseDown(defaultInput());
    expect(optionTexts()).toHaveLength(2);
  });

  it('does not add a second chip for a whitespace variant of a selected id', () => {
    render(<Harness initial={{ models: ['sd'], defaultModel: '' }} />);
    fireEvent.change(modelsInput(), { target: { value: ' sd' } });
    fireEvent.keyDown(modelsInput(), { key: 'Enter' });
    expect(screen.getAllByText('sd')).toHaveLength(1);
  });

  it('lists every option when the default is already set', () => {
    render(<Harness initial={{ models: [], defaultModel: 'sd' }} />);
    fireEvent.mouseDown(defaultInput());
    expect(optionTexts()).toHaveLength(2);
  });
});

describe('mcpImageWarningText', () => {
  it('returns the raw code for an unknown code', () => {
    expect(mcpImageWarningText(t, 'mcp.something_new')).toBe('mcp.something_new');
    expect(mcpImageWarningText(t, 'mcp.default_model_no_edit')).toBe(
      t.mcpImageWarningDefaultNoEdit,
    );
  });
});
