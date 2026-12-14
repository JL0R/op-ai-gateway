// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import { pickerItems } from '../src/completionPicker';
import type { GatewayModel } from '../src/gatewayClient';

const m = (id: string, kind: 'chat' | 'completion', fim: boolean): GatewayModel => ({
  id,
  name: `Name ${id}`,
  wire: 'chat_completions',
  kind,
  fim,
  vision: false,
  reasoning: false,
});

describe('pickerItems', () => {
  const models = [
    m('chat1', 'chat', false),
    m('fim1', 'chat', true),
    m('cop', 'completion', true),
    m('chat2', 'chat', false),
    m('fim2', 'chat', true),
  ];

  it('lists Off, then FIM models, then chat models, each in list order', () => {
    expect(pickerItems(models, 'none').map((i) => [i.id, i.description])).toEqual([
      ['', ''],
      ['fim1', 'FIM'],
      ['cop', 'Copilot · FIM'],
      ['fim2', 'FIM'],
      ['chat1', 'Chat'],
      ['chat2', 'Chat'],
    ]);
  });

  it('labels with the model name and Off', () => {
    const items = pickerItems(models, '');
    expect(items[0]?.label).toBe('Off');
    expect(items[1]?.label).toBe('Name fim1');
  });

  it('appends "current" to the description of the current model', () => {
    const d = (cur: string) =>
      Object.fromEntries(pickerItems(models, cur).map((i) => [i.id, i.description]));
    expect(d('fim2').fim2).toBe('FIM · current');
    expect(d('cop').cop).toBe('Copilot · FIM · current');
    expect(d('chat1').chat1).toBe('Chat · current');
    expect(d('')['']).toBe('current');
  });

  it('marks the current model, Off when none', () => {
    expect(pickerItems(models, 'chat2').filter((i) => i.picked)).toEqual([
      expect.objectContaining({ id: 'chat2' }),
    ]);
    expect(
      pickerItems(models, '')
        .filter((i) => i.picked)
        .map((i) => i.id),
    ).toEqual(['']);
  });
});
