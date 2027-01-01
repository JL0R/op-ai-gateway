// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { WorkloadImageChoice } from '../api';
import { messages } from '../i18n';
import { WorkloadImagePicker } from './WorkloadImagePicker';

afterEach(cleanup);

const REF_NEW = `op-images.invalid/agent-codex@sha256:${'a'.repeat(64)}`;
const REF_OLD = `op-images.invalid/agent-codex@sha256:${'b'.repeat(64)}`;
const REF_WEB = `op-images.invalid/web-app@sha256:${'c'.repeat(64)}`;

const CHOICES: WorkloadImageChoice[] = [
  {
    name: 'agent-codex',
    versions: [
      {
        version: '20261230-1000',
        reference: REF_NEW,
        built_at: '2026-12-30T10:00:00Z',
        latest: true,
      },
      {
        version: '20261229-0900',
        reference: REF_OLD,
        built_at: '2026-12-29T09:00:00Z',
        latest: false,
      },
    ],
  },
  {
    name: 'web-app',
    versions: [
      { version: '1.0', reference: REF_WEB, built_at: '2026-12-01T00:00:00Z', latest: true },
    ],
  },
];

describe.each(['de', 'en'] as const)('WorkloadImagePicker [%s]', (locale) => {
  const t = messages[locale];

  function renderPicker(value = '') {
    const onPick = vi.fn();
    render(
      <WorkloadImagePicker t={t} idPrefix="p" choices={CHOICES} value={value} onPick={onPick} />,
    );
    return onPick;
  }

  function open(label: string) {
    fireEvent.mouseDown(screen.getByRole('combobox', { name: label }));
  }

  it('lists images and versions, latest first', () => {
    renderPicker(REF_NEW);
    open(t.workloadImagePickerImage);
    expect(screen.getAllByRole('option').map((o) => o.textContent)).toEqual([
      t.workloadImagePickerNone,
      'agent-codex',
      'web-app',
    ]);
    fireEvent.keyDown(screen.getByRole('listbox'), { key: 'Escape' });
    open(t.workloadImagePickerVersion);
    expect(screen.getAllByRole('option').map((o) => o.textContent)).toEqual([
      t.workloadImagePickerLatest('20261230-1000'),
      '20261229-0900',
    ]);
  });

  it('writes the reference', () => {
    const onPick = renderPicker();
    open(t.workloadImagePickerImage);
    fireEvent.click(screen.getByRole('option', { name: 'agent-codex' }));
    // The image alone writes its latest version.
    expect(onPick).toHaveBeenLastCalledWith(REF_NEW);
  });

  it('writes the reference of a chosen older version', () => {
    const onPick = renderPicker(REF_NEW);
    open(t.workloadImagePickerVersion);
    fireEvent.click(screen.getByRole('option', { name: '20261229-0900' }));
    expect(onPick).toHaveBeenLastCalledWith(REF_OLD);
  });

  it('clears the field for the own-reference option', () => {
    const onPick = renderPicker(REF_NEW);
    open(t.workloadImagePickerImage);
    fireEvent.click(screen.getByRole('option', { name: t.workloadImagePickerNone }));
    expect(onPick).toHaveBeenLastCalledWith('');
  });

  it('writes nothing for a typed registry reference and shows no catalog selection', () => {
    const onPick = renderPicker('registry.example/app@sha256:abc');
    expect(onPick).not.toHaveBeenCalled();
    expect(screen.getByRole('combobox', { name: t.workloadImagePickerVersion })).toHaveAttribute(
      'aria-disabled',
      'true',
    );
  });
});
