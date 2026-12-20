// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import type { ModelOption } from '../api';
import { mcpImageWarnings } from './mcpImageWarnings';

function m(id: string, image: boolean, imageEdit = false): ModelOption {
  return { id, image, image_edit: imageEdit } as ModelOption;
}

const listing = [m('sd', true, true), m('flux', true, false), m('chat', false)];

describe('mcpImageWarnings', () => {
  it('has no warnings for usable models and an editing default', () => {
    expect(mcpImageWarnings(['sd', 'flux'], 'sd', listing)).toEqual([]);
  });

  it('flags an unknown model', () => {
    expect(mcpImageWarnings(['typo'], '', listing)).toEqual([
      { code: 'mcp.image_model_unknown', model: 'typo' },
    ]);
  });

  it('flags a listed model that cannot generate images', () => {
    expect(mcpImageWarnings(['chat'], '', listing)).toEqual([
      { code: 'mcp.image_model_not_image', model: 'chat' },
    ]);
  });

  it('flags a default that cannot edit', () => {
    expect(mcpImageWarnings([], 'flux', listing)).toEqual([
      { code: 'mcp.default_model_no_edit', model: 'flux' },
    ]);
  });

  it('checks an id that is both a model and the default once', () => {
    expect(mcpImageWarnings(['typo'], 'typo', listing)).toEqual([
      { code: 'mcp.image_model_unknown', model: 'typo' },
    ]);
    expect(mcpImageWarnings(['flux'], 'flux', listing)).toEqual([
      { code: 'mcp.default_model_no_edit', model: 'flux' },
    ]);
  });

  it('checks the models in stored order, then the default', () => {
    expect(mcpImageWarnings(['chat', 'typo'], 'other', listing)).toEqual([
      { code: 'mcp.image_model_not_image', model: 'chat' },
      { code: 'mcp.image_model_unknown', model: 'typo' },
      { code: 'mcp.image_model_unknown', model: 'other' },
    ]);
  });

  it('gives no edit warning for a non-image default, only the image one', () => {
    expect(mcpImageWarnings([], 'chat', listing)).toEqual([
      { code: 'mcp.image_model_not_image', model: 'chat' },
    ]);
  });

  it('gives no warnings for an empty or missing listing', () => {
    expect(mcpImageWarnings(['x'], 'y', [])).toEqual([]);
    expect(mcpImageWarnings(['x'], 'y', null)).toEqual([]);
  });

  it('trims ids', () => {
    expect(mcpImageWarnings([' sd '], ' sd ', listing)).toEqual([]);
  });
});
