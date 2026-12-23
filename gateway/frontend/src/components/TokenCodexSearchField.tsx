// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { Translation } from './shared/types';
import { SelectField } from './shared/SelectField';

export const CODEX_SEARCH_AUTO = 'auto';

// The draft a token row opens with: the stored mode, "auto" when none is stored.
export function codexSearchDraftFromToken(token: { codex_search_mode?: string }): string {
  return token.codex_search_mode || CODEX_SEARCH_AUTO;
}

// The per-token "Codex web search" setting: who answers Codex's standalone web
// search. Automatic lets OpenAI search for subscription models and the gateway
// for every other model; Gateway always uses the gateway's own hosted web
// search, OpenAI behaves like Automatic (gateway search when the model has no
// subscription), Off refuses the search. The
// four values are a closed set, so unlike the image target there is nothing to
// load and nothing that can lapse.
export function TokenCodexSearchField({
  t,
  idPrefix,
  value,
  onChange,
}: Readonly<{
  t: Translation;
  idPrefix: string;
  value: string;
  onChange: (next: string) => void;
}>) {
  return (
    <SelectField
      id={`${idPrefix}-codex-search`}
      label={t.tokenCodexSearchLabel}
      value={value}
      onChange={(e) => onChange(String(e.target.value))}
      helperText={t.tokenCodexSearchNote}
      fullWidth
    >
      <option value={CODEX_SEARCH_AUTO}>{t.tokenCodexSearchAuto}</option>
      <option value="gateway">{t.tokenCodexSearchGateway}</option>
      <option value="vendor">{t.tokenCodexSearchVendor}</option>
      <option value="off">{t.tokenCodexSearchOff}</option>
    </SelectField>
  );
}
