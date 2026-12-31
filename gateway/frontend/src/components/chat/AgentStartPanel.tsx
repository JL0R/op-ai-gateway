// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useMemo, useRef, useState } from 'react';
import {
  Box,
  Button,
  Checkbox,
  FormControlLabel,
  MenuItem,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import type { AgentTemplateRef, ModelOption, PortalToken, VaultEntryRef } from '../../api';
import type { Translation } from '../shared/types';
import { modelOptionLabel } from './chatDerivations';
import type { AgentStartParams } from './useAgentChat';

// The tokens that may be the parent of a session of the template: usable ones with agent
// access to it.
export function agentParentTokens(tokens: PortalToken[], templateId: string): PortalToken[] {
  return tokens.filter(
    (tk) =>
      tk.status === 'active' &&
      (tk.agent_access === 'all' ||
        (tk.agent_access === 'selected' && (tk.agent_template_ids ?? []).includes(templateId))),
  );
}

// The parent token field's helper text: the refusal after a start without a token, a
// hint when no token may be the parent, else the field's help.
export function parentTokenHelp(t: Translation, refused: boolean, parentCount: number): string {
  if (refused) return t.agentStartTokenRequired;
  if (parentCount === 0) return t.agentStartNoToken;
  return t.agentStartParentTokenHelp;
}

export function AgentStartPanel({
  t,
  template,
  tokens,
  loadVaultEntries,
  fetchModels,
  initialTokenId,
  busy,
  onStart,
}: Readonly<{
  t: Translation;
  template: AgentTemplateRef;
  tokens: PortalToken[];
  loadVaultEntries: () => Promise<VaultEntryRef[]>;
  // The agent models a token reaches (GET /api/portal/models?agent=1 as that token).
  fetchModels: (tokenId: string) => Promise<ModelOption[]>;
  initialTokenId?: string;
  busy?: boolean;
  onStart: (prompt: string, params: AgentStartParams) => void;
}>) {
  const parents = useMemo(() => agentParentTokens(tokens, template.id), [tokens, template.id]);
  const [tokenId, setTokenId] = useState(
    parents.some((p) => p.id === initialTokenId) ? (initialTokenId ?? '') : '',
  );
  const [repoUrl, setRepoUrl] = useState(template.repo_url ?? '');
  const [repoRef, setRepoRef] = useState(template.repo_ref ?? '');
  const [vault, setVault] = useState<VaultEntryRef[]>([]);
  const [picked, setPicked] = useState<string[]>([]);
  const [prompt, setPrompt] = useState('');
  const [refused, setRefused] = useState(false);
  // The models of the chosen token; '' stands for the agent default.
  const [models, setModels] = useState<ModelOption[]>([]);
  const [model, setModel] = useState('');
  const locked = template.repo_user_editable === false;

  useEffect(() => {
    let cancelled = false;
    loadVaultEntries()
      .then((rows) => {
        if (!cancelled) setVault(rows);
      })
      .catch(() => {
        if (!cancelled) setVault([]);
      });
    return () => {
      cancelled = true;
    };
  }, [loadVaultEntries]);

  // A token with a server override keeps its server-locked listing, so it offers only the
  // agent default (the same rule as the chat picker).
  const modelToken = parents.find((p) => p.id === tokenId);
  const modelTokenId = modelToken && (modelToken.server_override ?? '') === '' ? tokenId : '';
  const fetchModelsRef = useRef(fetchModels);
  fetchModelsRef.current = fetchModels;
  const defaultModel = template.default_model ?? '';

  // Reloads the list when the token changes. A pick of the previous token's list never
  // survives: it is reset to the template default when listed, else to the agent default.
  // The cleanup drops a slow earlier fetch that lands after a newer one.
  useEffect(() => {
    setModels([]);
    setModel('');
    if (modelTokenId === '') return;
    let cancelled = false;
    fetchModelsRef
      .current(modelTokenId)
      .then((rows) => {
        if (cancelled) return;
        const list = Array.isArray(rows) ? rows : [];
        setModels(list);
        setModel(
          defaultModel !== '' && list.some((m) => m.id === defaultModel) ? defaultModel : '',
        );
      })
      .catch(() => {
        // A failed fetch leaves the agent default as the only (usable) choice.
      });
    return () => {
      cancelled = true;
    };
  }, [modelTokenId, defaultModel]);

  const chooseToken = (id: string) => {
    setTokenId(id);
    setRefused(false);
    // The entries the token's agent sessions may use are preselected (those the user can use).
    const token = parents.find((p) => p.id === id);
    const allowed = new Set(vault.map((v) => v.id));
    setPicked((token?.vault_entry_ids ?? []).filter((v) => allowed.has(v)));
  };

  const toggle = (id: string) =>
    setPicked((prev) => (prev.includes(id) ? prev.filter((v) => v !== id) : [...prev, id]));

  const start = () => {
    if (tokenId === '') {
      setRefused(true);
      return;
    }
    const text = prompt.trim();
    if (text === '') return;
    onStart(text, {
      templateId: template.id,
      tokenId,
      repo: { url: repoUrl.trim(), ref: repoRef.trim() },
      vaultIds: picked,
      ...(model === '' ? {} : { model }),
    });
  };

  return (
    <Box
      component="form"
      noValidate
      data-testid="agent-start-panel"
      aria-label={t.agentStartTitle}
      onSubmit={(e) => {
        e.preventDefault();
        start();
      }}
      sx={{ display: 'grid', gap: 1.75, maxWidth: 560 }}
    >
      <Typography sx={{ fontWeight: 700 }}>
        {t.agentStartTitle}: {template.name}
      </Typography>
      {template.description && (
        <Typography sx={{ color: 'var(--muted)', fontSize: 13 }}>{template.description}</Typography>
      )}
      <TextField
        size="small"
        label={t.agentStartRepoUrl}
        value={repoUrl}
        disabled={locked}
        helperText={locked ? t.agentStartRepoLocked : undefined}
        onChange={(e) => setRepoUrl(e.target.value)}
      />
      <TextField
        size="small"
        label={t.agentStartRepoRef}
        value={repoRef}
        disabled={locked}
        onChange={(e) => setRepoRef(e.target.value)}
      />
      <TextField
        size="small"
        select
        required
        label={t.agentStartParentToken}
        value={tokenId}
        error={refused}
        helperText={parentTokenHelp(t, refused, parents.length)}
        onChange={(e) => chooseToken(e.target.value)}
      >
        {parents.map((p) => (
          <MenuItem key={p.id} value={p.id}>
            {p.name}
          </MenuItem>
        ))}
      </TextField>
      <TextField
        size="small"
        select
        label={t.agentStartModel}
        value={model}
        onChange={(e) => setModel(e.target.value)}
        slotProps={{ select: { displayEmpty: true } }}
      >
        <MenuItem value="">{t.agentStartModelAgentDefault}</MenuItem>
        {models.map((m) => (
          <MenuItem key={m.id} value={m.id}>
            {modelOptionLabel(m)}
          </MenuItem>
        ))}
      </TextField>
      <Box role="group" aria-label={t.agentStartVault}>
        <Typography sx={{ fontWeight: 700, fontSize: 13 }}>{t.agentStartVault}</Typography>
        {vault.length === 0 ? (
          <Typography sx={{ color: 'var(--muted)', fontSize: 13 }}>
            {t.agentStartVaultNone}
          </Typography>
        ) : (
          <Stack>
            <Typography sx={{ color: 'var(--muted)', fontSize: 12 }}>
              {t.agentStartVaultHint}
            </Typography>
            {vault.map((v) => (
              <FormControlLabel
                key={v.id}
                label={`${v.name} (${v.kind})`}
                control={<Checkbox checked={picked.includes(v.id)} onChange={() => toggle(v.id)} />}
              />
            ))}
          </Stack>
        )}
      </Box>
      <TextField
        size="small"
        multiline
        minRows={3}
        label={t.agentStartPromptLabel}
        value={prompt}
        onChange={(e) => setPrompt(e.target.value)}
      />
      <Box>
        <Button type="submit" variant="contained" disabled={busy || prompt.trim() === ''}>
          {t.agentStartButton}
        </Button>
      </Box>
    </Box>
  );
}
