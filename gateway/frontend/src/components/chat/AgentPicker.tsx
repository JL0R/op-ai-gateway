// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { Box, ToggleButton, ToggleButtonGroup } from '@mui/material';
import type { AgentTemplateRef } from '../../api';
import type { Translation } from '../shared/types';
import { SearchableSelect } from '../shared/SearchableSelect';

// The second tab of the chat's model selector (spec §4): "Agents" lists the templates the user
// may start. Choosing one turns the empty chat into an agent chat.
export function AgentPicker({
  t,
  templates,
  agentsTab,
  onTab,
  templateId,
  onTemplate,
}: Readonly<{
  t: Translation;
  templates: AgentTemplateRef[];
  agentsTab: boolean;
  onTab: (agents: boolean) => void;
  templateId: string;
  onTemplate: (id: string) => void;
}>) {
  return (
    <Box sx={{ display: 'grid', gridTemplateColumns: 'minmax(0, 460px)', gap: 1.5, mb: 2 }}>
      <ToggleButtonGroup
        exclusive
        size="small"
        value={agentsTab ? 'agents' : 'models'}
        onChange={(_, v: string | null) => {
          if (v) onTab(v === 'agents');
        }}
        aria-label={t.chatModel}
      >
        <ToggleButton value="models">{t.chatPickerModels}</ToggleButton>
        <ToggleButton value="agents">{t.chatPickerAgents}</ToggleButton>
      </ToggleButtonGroup>
      {agentsTab && (
        <SearchableSelect
          id="chat-agent-template"
          label={t.agentPickerLabel}
          value={templateId}
          onChange={onTemplate}
          options={templates.map((tpl) => ({ value: tpl.id, label: tpl.name }))}
        />
      )}
    </Box>
  );
}
