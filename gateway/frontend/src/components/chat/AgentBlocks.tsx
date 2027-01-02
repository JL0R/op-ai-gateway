// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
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
import type { MessageKey, Translation } from '../shared/types';
import { toolDownloadName } from '../shared/toolResultFile';
import { TextDownloadButton } from '../ToolCallBlocks';
import { ToolResultFiles } from '../ToolResultFiles';
import { AnswerBody } from '../AnswerBody';
import {
  agentToolFiles,
  elicitationOf,
  hasDiff,
  permissionOf,
  toolContentText,
  type AgentDocMessage,
  type AgentPlanEntry,
  type AgentToolCall,
  type ElicitationRequest,
  type PermissionRequest,
} from './agentDoc';

// A request of the agent that waits for an answer: a permission card or a form.
export type AgentPending = {
  requestId: string;
  kind: 'permission' | 'elicitation';
  params: unknown;
};

const blockSx = {
  mt: 1.25,
  border: '1px solid var(--line)',
  bgcolor: 'var(--page)',
  borderRadius: '8px',
  color: 'var(--text)',
  fontSize: 13,
  '& > summary': { cursor: 'pointer', p: '8px 12px', fontWeight: 700 },
} as const;

const preSx = {
  m: 0,
  p: '8px 12px',
  whiteSpace: 'pre-wrap',
  overflowWrap: 'anywhere',
  fontFamily: 'monospace',
  fontSize: 12,
} as const;

const toolStatusKeys: Record<string, MessageKey> = {
  pending: 'agentToolStatusPending',
  in_progress: 'agentToolStatusInProgress',
  completed: 'agentToolStatusCompleted',
  failed: 'agentToolStatusFailed',
};

const permissionKinds: Record<string, MessageKey> = {
  allow_once: 'agentPermissionAllowOnce',
  allow_always: 'agentPermissionAllowAlways',
  reject_once: 'agentPermissionRejectOnce',
  reject_always: 'agentPermissionRejectAlways',
};

const stopKeys: Record<string, MessageKey> = {
  end_turn: 'agentStopEndTurn',
  max_tokens: 'agentStopMaxTokens',
  refusal: 'agentStopRefusal',
  cancelled: 'agentStopCancelled',
  interrupted: 'agentStopInterrupted',
};

// The label of a permission option: the localized one for the four ACP kinds, the agent's own
// name for any other kind.
export function permissionOptionLabel(
  t: Translation,
  option: { kind: string; name: string },
): string {
  const key = permissionKinds[option.kind];
  return key ? t[key] : option.name;
}

// A tool call of the agent: its title, kind and status, and its text with a download. A file
// the gateway kept in the chat for the call (its reference line is in the text) is offered as
// the same download chip a chat run's tool file gets.
// The text of a session divider: how the new session picked the conversation up.
function dividerText(t: Translation, resume: AgentDocMessage['resume']): string {
  switch (resume) {
    case 'state':
      return t.agentSessionDividerState;
    case 'transcript':
      return t.agentSessionDividerTranscript;
    case 'none':
      return t.agentSessionDividerNone;
    default:
      return t.agentSessionDivider;
  }
}

export function AgentToolBlock({ t, call }: Readonly<{ t: Translation; call: AgentToolCall }>) {
  const text = toolContentText(call.content);
  const diff = hasDiff(call.content);
  const files = agentToolFiles(text);
  const statusKey = call.status ? toolStatusKeys[call.status] : undefined;
  return (
    <Box component="details" data-testid="agent-tool" sx={blockSx}>
      <summary>
        {call.title || call.id}
        {call.kind && (
          <Typography component="span" sx={{ ml: 1, color: 'var(--muted)', fontSize: 12 }}>
            {call.kind}
          </Typography>
        )}
        {call.status && (
          <Typography
            component="span"
            data-testid="agent-tool-status"
            sx={{ ml: 1, color: 'var(--muted)', fontSize: 12 }}
          >
            {statusKey ? t[statusKey] : call.status}
          </Typography>
        )}
      </summary>
      {text === '' ? (
        <Typography sx={{ p: '4px 12px', color: 'var(--muted)', fontSize: 12 }}>
          {t.agentToolNoContent}
        </Typography>
      ) : (
        <>
          <TextDownloadButton
            t={t}
            filename={toolDownloadName(
              'agent',
              call.kind || 'tool',
              call.id,
              null,
              diff ? 'diff' : 'txt',
            )}
            text={text}
            mime={diff ? 'text/x-diff' : 'text/plain'}
          />
          <Box component="pre" sx={preSx}>
            {text}
          </Box>
          {files.length > 0 && (
            <Box sx={{ px: '12px', pb: '8px' }}>
              <ToolResultFiles t={t} files={files} />
            </Box>
          )}
        </>
      )}
    </Box>
  );
}

// The plan's entries with a React key each. ACP plan entries carry no id (the agent
// resends the whole plan on every change), so the key is the entry's content, prefixed
// with the count of earlier entries of the same content to keep repeated steps apart.
export function keyedPlanEntries(plan: AgentPlanEntry[]): { key: string; entry: AgentPlanEntry }[] {
  const seen = new Map<string, number>();
  return plan.map((entry) => {
    const n = seen.get(entry.content) ?? 0;
    seen.set(entry.content, n + 1);
    return { key: `${n}:${entry.content}`, entry };
  });
}

export function PlanBlock({ t, plan }: Readonly<{ t: Translation; plan: AgentPlanEntry[] }>) {
  return (
    <Box data-testid="agent-plan" sx={{ ...blockSx, p: '8px 12px' }}>
      <Typography sx={{ fontWeight: 700, fontSize: 13 }}>{t.agentPlanTitle}</Typography>
      <Box component="ul" sx={{ m: 0, pl: 0, listStyle: 'none' }}>
        {keyedPlanEntries(plan).map(({ key, entry }) => (
          <li key={key}>
            <label>
              <input type="checkbox" checked={entry.status === 'completed'} readOnly />{' '}
              <span
                style={{
                  textDecoration: entry.status === 'completed' ? 'line-through' : 'none',
                  fontWeight: entry.status === 'in_progress' ? 700 : 400,
                }}
              >
                {entry.content}
              </span>
            </label>
          </li>
        ))}
      </Box>
    </Box>
  );
}

export function StopMarker({ t, reason }: Readonly<{ t: Translation; reason: string }>) {
  const key = stopKeys[reason];
  return (
    <Typography
      data-testid="agent-stop-reason"
      sx={{ mt: 1, color: 'var(--muted)', fontSize: 12, fontStyle: 'italic' }}
    >
      — {key ? t[key] : t.agentSessionStopReason(reason)} —
    </Typography>
  );
}

export function PermissionCard({
  t,
  request,
  onAnswer,
}: Readonly<{
  t: Translation;
  request: PermissionRequest;
  onAnswer: (optionId: string) => void | Promise<void>;
}>) {
  // The buttons wait while an answer is on its way, so a double click cannot post twice.
  const [sending, setSending] = useState(false);
  const answer = async (optionId: string) => {
    setSending(true);
    try {
      await onAnswer(optionId);
    } finally {
      setSending(false);
    }
  };
  return (
    <Box
      data-testid="agent-permission"
      role="group"
      aria-label={t.agentPermissionTitle}
      sx={{ ...blockSx, p: '8px 12px', borderColor: 'var(--accent, var(--line))' }}
    >
      <Typography sx={{ fontWeight: 700, fontSize: 13 }}>
        {request.mcp ? t.agentPermissionMcp : t.agentPermissionTitle}
      </Typography>
      <Typography sx={{ fontSize: 13, mb: 1 }}>{request.title}</Typography>
      <Stack direction="row" sx={{ flexWrap: 'wrap', gap: 1 }}>
        {request.options.map((o) => (
          <Button
            key={o.optionId}
            size="small"
            variant="outlined"
            disabled={sending}
            onClick={() => void answer(o.optionId)}
          >
            {permissionOptionLabel(t, o)}
          </Button>
        ))}
      </Stack>
    </Box>
  );
}

type FormValues = Record<string, string | boolean>;

// The response object of a form: numbers as numbers, empty optional fields left out.
function formContent(req: ElicitationRequest, values: FormValues): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  for (const f of req.fields) {
    const v = values[f.key];
    if (f.type === 'boolean') {
      out[f.key] = v === true;
    } else if (typeof v === 'string' && v !== '') {
      out[f.key] = f.type === 'number' ? Number(v) : v;
    }
  }
  return out;
}

export function ElicitationForm({
  t,
  request,
  onSubmit,
  onCancel,
}: Readonly<{
  t: Translation;
  request: ElicitationRequest;
  onSubmit: (content: Record<string, unknown>) => void;
  onCancel: () => void;
}>) {
  const [values, setValues] = useState<FormValues>({});
  const missing = request.fields.some(
    (f) => f.required && f.type !== 'boolean' && (values[f.key] ?? '') === '',
  );
  const set = (key: string, v: string | boolean) => setValues((prev) => ({ ...prev, [key]: v }));
  return (
    <Box
      component="form"
      data-testid="agent-elicitation"
      aria-label={t.agentElicitationTitle}
      onSubmit={(e) => {
        e.preventDefault();
        if (!missing) onSubmit(formContent(request, values));
      }}
      sx={{ ...blockSx, p: '8px 12px' }}
    >
      <Typography sx={{ fontWeight: 700, fontSize: 13 }}>{t.agentElicitationTitle}</Typography>
      {request.message && <Typography sx={{ fontSize: 13, mb: 1 }}>{request.message}</Typography>}
      <Stack sx={{ gap: 1.25 }}>
        {request.fields.map((f) => {
          if (f.type === 'boolean') {
            return (
              <FormControlLabel
                key={f.key}
                label={f.title}
                control={
                  <Checkbox
                    checked={values[f.key] === true}
                    onChange={(e) => set(f.key, e.target.checked)}
                  />
                }
              />
            );
          }
          return (
            <TextField
              key={f.key}
              size="small"
              label={f.title}
              helperText={f.description || undefined}
              required={f.required}
              select={f.type === 'enum'}
              type={f.type === 'number' ? 'number' : 'text'}
              value={(values[f.key] as string | undefined) ?? ''}
              onChange={(e) => set(f.key, e.target.value)}
            >
              {f.type === 'enum' &&
                f.options.map((o) => (
                  <MenuItem key={o.value} value={o.value}>
                    {o.label}
                  </MenuItem>
                ))}
            </TextField>
          );
        })}
      </Stack>
      <Stack direction="row" sx={{ gap: 1, mt: 1.5 }}>
        <Button type="submit" size="small" variant="contained" disabled={missing}>
          {t.agentElicitationSubmit}
        </Button>
        <Button size="small" variant="outlined" onClick={onCancel}>
          {t.agentElicitationCancel}
        </Button>
      </Stack>
    </Box>
  );
}

// One pending request as its card or form.
function PendingView({
  t,
  pending,
  onPermission,
  onElicitation,
}: Readonly<{
  t: Translation;
  pending: AgentPending;
  onPermission: (requestId: string, optionId: string) => void | Promise<void>;
  onElicitation: (requestId: string, response: unknown) => void | Promise<void>;
}>) {
  if (pending.kind === 'permission') {
    return (
      <PermissionCard
        t={t}
        request={permissionOf(pending.params)}
        onAnswer={(optionId) => onPermission(pending.requestId, optionId)}
      />
    );
  }
  return (
    <ElicitationForm
      t={t}
      request={elicitationOf(pending.params)}
      onSubmit={(content) => onElicitation(pending.requestId, { action: 'accept', content })}
      onCancel={() => onElicitation(pending.requestId, { action: 'cancel' })}
    />
  );
}

function MessageView({
  t,
  message,
  cardsFor,
}: Readonly<{
  t: Translation;
  message: AgentDocMessage;
  cardsFor: (toolCallId: string) => React.ReactNode;
}>) {
  if (message.divider) {
    return (
      <Box
        data-testid="agent-divider"
        role="separator"
        sx={{
          my: 2,
          textAlign: 'center',
          color: 'var(--muted)',
          fontSize: 12,
          borderTop: '1px solid var(--line)',
        }}
      >
        {dividerText(t, message.resume)}
      </Box>
    );
  }
  const isUser = message.role === 'user';
  return (
    <Box
      data-testid={isUser ? 'agent-user-message' : 'agent-assistant-message'}
      sx={{ mb: 2, ...(isUser ? { textAlign: 'right' } : {}) }}
    >
      {isUser && message.origin === 'acp' && (
        <Typography
          component="span"
          data-testid="agent-origin-badge"
          sx={{
            mr: 1,
            color: 'var(--muted)',
            fontSize: 11,
            border: '1px solid var(--line)',
            px: 0.75,
          }}
        >
          {t.agentViaAcp}
        </Typography>
      )}
      {message.reasoning && (
        <Box component="details" data-testid="agent-reasoning" sx={blockSx}>
          <summary>{t.agentThinking}</summary>
          <Box component="pre" sx={preSx}>
            {message.reasoning}
          </Box>
        </Box>
      )}
      {message.plan && message.plan.length > 0 && <PlanBlock t={t} plan={message.plan} />}
      {message.content &&
        (isUser ? (
          <Typography sx={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}>
            {message.content}
          </Typography>
        ) : (
          // The agent answers in Markdown: the normal chat's renderer, with its sanitization
          // (no raw HTML).
          <AnswerBody text={message.content} raw={false} />
        ))}
      {message.toolCalls?.map((call) => (
        <Box key={call.id}>
          <AgentToolBlock t={t} call={call} />
          {cardsFor(call.id)}
        </Box>
      ))}
      {message.error && (
        <Typography role="alert" sx={{ color: 'var(--danger, #b00020)', fontSize: 13 }}>
          {message.error}
        </Typography>
      )}
      {!isUser &&
        message.status !== 'pending' &&
        (message.stopReason || message.status === 'interrupted') && (
          <StopMarker t={t} reason={message.stopReason || 'interrupted'} />
        )}
    </Box>
  );
}

// The agent chat's transcript: the messages with their blocks, each pending permission request
// as a card under the tool block it concerns (or after the transcript when none matches).
export function AgentTranscript({
  t,
  messages,
  pending,
  onPermission,
  onElicitation,
}: Readonly<{
  t: Translation;
  messages: AgentDocMessage[];
  pending: AgentPending[];
  onPermission: (requestId: string, optionId: string) => void | Promise<void>;
  onElicitation: (requestId: string, response: unknown) => void | Promise<void>;
}>) {
  const known = new Set<string>();
  for (const m of messages) for (const c of m.toolCalls ?? []) known.add(c.id);
  const attached = (p: AgentPending) =>
    p.kind === 'permission' && known.has(permissionOf(p.params).toolCallId);
  const render = (p: AgentPending) => (
    <PendingView
      key={p.requestId}
      t={t}
      pending={p}
      onPermission={onPermission}
      onElicitation={onElicitation}
    />
  );
  return (
    <>
      {messages.map((m) => (
        <MessageView
          key={m.id}
          t={t}
          message={m}
          cardsFor={(id) =>
            pending
              .filter((p) => attached(p) && permissionOf(p.params).toolCallId === id)
              .map(render)
          }
        />
      ))}
      {pending.filter((p) => !attached(p)).map(render)}
    </>
  );
}
