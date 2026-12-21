// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useRef, useState } from 'react';
import { Box, FormHelperText } from '@mui/material';
import type { AgentAccess, AgentTemplateRef, VaultEntryRef } from '../api';
import type { Translation } from './shared/types';
import { MultiSelectField } from './shared/MultiSelectField';
import { SelectField } from './shared/SelectField';

// The agent access state of a token form.
export type AgentAccessDraft = {
  access: AgentAccess;
  templateIds: string[];
  vaultEntryIds: string[];
};

export const emptyAgentAccessDraft: AgentAccessDraft = {
  access: 'none',
  templateIds: [],
  vaultEntryIds: [],
};

// The draft a token row opens with. A stored selection is kept whatever the
// access, so a plain save sends it back unchanged.
export function agentAccessDraftFromToken(token: {
  agent_access?: AgentAccess;
  agent_template_ids?: string[];
  vault_entry_ids?: string[];
}): AgentAccessDraft {
  return {
    access: token.agent_access ?? 'none',
    templateIds: token.agent_template_ids ?? [],
    vaultEntryIds: token.vault_entry_ids ?? [],
  };
}

// The request fields of a draft. The template list goes only in the selected
// mode; the vault selection goes whenever agents are on at all (with none the
// stored selection is left alone, as the picker is hidden).
export function agentAccessRequest(draft: AgentAccessDraft): {
  agent_access: AgentAccess;
  agent_template_ids?: string[];
  vault_entry_ids?: string[];
} {
  return {
    agent_access: draft.access,
    ...(draft.access === 'selected' ? { agent_template_ids: draft.templateIds } : {}),
    ...(draft.access === 'none' ? {} : { vault_entry_ids: draft.vaultEntryIds }),
  };
}

function vaultOptionLabel(e: VaultEntryRef, t: Translation): string {
  return e.shared ? `${e.name} (${t.tokenAgentVaultShared})` : e.name;
}

// The token's agent access (agent workloads): none, every template the owner may
// start, or a selection from them, plus the vault entries its agent sessions may
// use. The vault picker lists only the entries the owner may use (the server
// filters). A stored id the owner can no longer use is kept in the list (so a
// plain save sends it back unchanged) and marked "no longer usable".
export function TokenAgentAccessField({
  t,
  idPrefix,
  value,
  onChange,
  loadTemplates,
  loadVaultEntries,
  loadKey,
}: Readonly<{
  t: Translation;
  idPrefix: string;
  value: AgentAccessDraft;
  onChange: (next: AgentAccessDraft) => void;
  // The templates the owner may start and the vault entries the owner may
  // select; reloaded when loadKey changes.
  loadTemplates: () => Promise<AgentTemplateRef[]>;
  loadVaultEntries: () => Promise<VaultEntryRef[]>;
  loadKey: string;
}>) {
  const [templates, setTemplates] = useState<AgentTemplateRef[] | null>(null);
  const [entries, setEntries] = useState<VaultEntryRef[] | null>(null);
  const templatesRef = useRef(loadTemplates);
  templatesRef.current = loadTemplates;
  const entriesRef = useRef(loadVaultEntries);
  entriesRef.current = loadVaultEntries;
  const needsTemplates = value.access === 'selected';
  const needsEntries = value.access !== 'none';

  useEffect(() => {
    if (!needsTemplates) return;
    let live = true;
    setTemplates(null);
    templatesRef.current().then(
      (rows) => {
        if (live) setTemplates(rows);
      },
      () => {
        if (live) setTemplates([]);
      },
    );
    return () => {
      live = false;
    };
  }, [loadKey, needsTemplates]);

  useEffect(() => {
    if (!needsEntries) return;
    let live = true;
    setEntries(null);
    entriesRef.current().then(
      (rows) => {
        if (live) setEntries(rows);
      },
      () => {
        if (live) setEntries([]);
      },
    );
    return () => {
      live = false;
    };
  }, [loadKey, needsEntries]);

  const templateList = templates ?? [];
  const knownTemplates = new Set(templateList.map((x) => x.id));
  const templateOptions = [
    ...templateList.map((x) => ({ value: x.id, label: `${x.name} (${x.slug})` })),
    ...value.templateIds
      .filter((id) => !knownTemplates.has(id))
      .map((id) => ({
        value: id,
        label: templates ? `${id} · ${t.tokenAgentNoLongerUsable}` : id,
      })),
  ];
  const entryList = entries ?? [];
  const knownEntries = new Set(entryList.map((x) => x.id));
  const entryOptions = [
    ...entryList.map((x) => ({ value: x.id, label: vaultOptionLabel(x, t) })),
    ...value.vaultEntryIds
      .filter((id) => !knownEntries.has(id))
      .map((id) => ({ value: id, label: entries ? `${id} · ${t.tokenAgentNoLongerUsable}` : id })),
  ];

  return (
    <Box sx={{ display: 'grid', gap: 1.5 }} data-testid={`${idPrefix}-agent-access`}>
      <SelectField
        id={`${idPrefix}-agent-access`}
        label={t.tokenAgentAccessLabel}
        value={value.access}
        onChange={(e) => onChange({ ...value, access: e.target.value as AgentAccess })}
        helperText={t.tokenAgentAccessNote}
        fullWidth
      >
        <option value="none">{t.tokenAgentAccessNone}</option>
        <option value="all">{t.tokenAgentAccessAll}</option>
        <option value="selected">{t.tokenAgentAccessSelected}</option>
      </SelectField>
      {value.access === 'selected' && (
        <Box>
          <MultiSelectField
            id={`${idPrefix}-agent-templates`}
            label={t.tokenAgentTemplatesLabel}
            options={templateOptions}
            selected={value.templateIds}
            onChange={(ids) => onChange({ ...value, templateIds: ids })}
          />
          {templates !== null && templateList.length === 0 && (
            <FormHelperText>{t.tokenAgentNoneUsable}</FormHelperText>
          )}
        </Box>
      )}
      {value.access !== 'none' && (
        <Box>
          <MultiSelectField
            id={`${idPrefix}-agent-vault-entries`}
            label={t.tokenAgentVaultLabel}
            options={entryOptions}
            selected={value.vaultEntryIds}
            onChange={(ids) => onChange({ ...value, vaultEntryIds: ids })}
          />
          <FormHelperText>
            {entries !== null && entryList.length === 0
              ? t.tokenAgentVaultNone
              : t.tokenAgentVaultNote}
          </FormHelperText>
        </Box>
      )}
    </Box>
  );
}
