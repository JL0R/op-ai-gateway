// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import {
  COMPLETION_SYSTEM_PROMPT,
  chatRequest,
  fimRequest,
  lowestEffort,
} from '../../src/completions/requests';
import { model } from '../wires/helpers';

describe('requests', () => {
  it('builds the FIM body', () => {
    const ctx = { prefix: 'a', suffix: 'b', multiline: false };
    expect(fimRequest(model({ id: 'qwen', fim: true }), ctx)).toEqual({
      path: '/v1/completions',
      body: {
        model: 'qwen',
        prompt: 'a',
        suffix: 'b',
        max_tokens: 128,
        temperature: 0.2,
        stop: ['\n'],
        stream: false,
      },
    });
    const multi = fimRequest(model({ fim: true }), { ...ctx, multiline: true });
    expect((multi.body as { stop: string[] }).stop).toEqual(['\n\n']);
  });

  it('puts the system prompt and the lowest effort into the chat request', () => {
    const m = model({ wire: 'messages', reasoningLevels: ['high', 'low', 'medium'] });
    const req = chatRequest(
      m,
      { prefix: 'p', suffix: 's', multiline: false },
      {
        path: 'src/a.ts',
        languageId: 'typescript',
      },
    );
    expect(req.path).toBe('/v1/messages');
    const body = req.body as Record<string, unknown>;
    expect(body.system).toBe(COMPLETION_SYSTEM_PROMPT);
    expect(body.max_tokens).toBe(256);
    expect(body.output_config).toEqual({ effort: 'low' });
    const text = JSON.stringify(body.messages);
    expect(text).toContain('File: src/a.ts\\nLanguage: typescript\\n\\np<|CURSOR|>s');
    expect(text).toContain('single line');
  });

  it('sends no effort for a model without levels', () => {
    const m = model({ wire: 'messages' });
    expect(lowestEffort(m)).toBeUndefined();
    const req = chatRequest(
      m,
      { prefix: '', suffix: '', multiline: true },
      {
        path: 'a',
        languageId: 'x',
      },
    );
    expect(req.body).not.toHaveProperty('output_config');
  });

  it('orders effort levels', () => {
    expect(lowestEffort(model({ reasoningLevels: ['max', 'off', 'low'] }))).toBe('off');
    expect(lowestEffort(model({ reasoningLevels: ['xhigh', 'medium'] }))).toBe('medium');
  });
});
