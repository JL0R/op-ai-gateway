// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';
import {
  Box,
  Button,
  Checkbox,
  FormControlLabel,
  IconButton,
  Stack,
  Tooltip,
  Typography,
} from '@mui/material';
import DownloadIcon from '@mui/icons-material/Download';
import type { ChatContent } from './shared/chatContent';
import { filePartsOf, imageUrlsOf } from './shared/chatContent';
import { downloadText } from './shared/download';
import { downloadBinary } from './shared/downloadBinary';
import { mcpOutcomeLabel } from './shared/mcpLabels';
import { toolDownloadName, toolResultFile } from './shared/toolResultFile';
import { ToolResultFiles } from './ToolResultFiles';
import type { Translation } from './shared/types';
import type { ChatToolCall, ChatUiMessage } from './chat/ChatStore';

// The tool error text of a call the user denied (portal.ToolDeniedByUser): the gateway stores it as
// the tool error of the call, with the ordinary tool_error outcome.
const DENIED_BY_USER = 'denied_by_user';

function textOf(content: ChatContent): string {
  if (typeof content === 'string') return content;
  return content
    .filter((part): part is { type: 'text'; text: string } => part.type === 'text')
    .map((part) => part.text)
    .join('\n');
}

// The label of how a call ended: the chat-only outcomes (canceled by a Stop or a chat delete,
// denied by the user) first, then the call record's own outcome words.
export function toolOutcomeLabel(t: Translation, outcome: string, text: string): string {
  if (outcome === 'canceled') return t.chatToolOutcomeCanceled;
  if (text.trim() === DENIED_BY_USER) return t.chatToolOutcomeDenied;
  return mcpOutcomeLabel(t, outcome);
}

function argumentsText(args: unknown): string {
  if (typeof args === 'string') return args;
  try {
    return JSON.stringify(args ?? {}, null, 2);
  } catch {
    return String(args);
  }
}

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

// The images of a tool result, each with a download button. A failed download is shown inline
// next to the images (it cannot be a toast: this block renders without that provider in its
// standalone tests, like ImageTurn).
function ToolResultImages({
  t,
  call,
  images,
}: Readonly<{ t: Translation; call: ChatToolCall; images: string[] }>) {
  // The index of the image whose download failed most recently; cleared by the next success.
  const [failedIndex, setFailedIndex] = useState<number | null>(null);
  if (images.length === 0) return null;
  const save = (url: string, index: number) => {
    const name = (extension: string) =>
      toolDownloadName(call.serverSlug, call.tool, call.id, index, extension);
    void downloadBinary(name, url)
      .then((ok) => setFailedIndex(ok ? null : index))
      .catch(() => setFailedIndex(index));
  };
  return (
    <Box data-testid="tool-result-images" sx={{ display: 'flex', flexWrap: 'wrap', gap: 1, mt: 1 }}>
      {images.map((url, index) => (
        <Box key={url} sx={{ display: 'inline-flex', flexDirection: 'column', gap: 0.5 }}>
          <Box
            component="img"
            src={url}
            alt={t.chatToolCallImageAlt}
            sx={{ maxWidth: '100%', maxHeight: 320, borderRadius: '8px' }}
          />
          <Box sx={{ alignSelf: 'flex-end' }}>
            <Tooltip title={t.chatDownloadImage}>
              <IconButton
                size="small"
                aria-label={t.chatDownloadImage}
                onClick={() => save(url, index)}
              >
                <DownloadIcon fontSize="small" />
              </IconButton>
            </Tooltip>
          </Box>
          {failedIndex === index && (
            <Typography role="alert" color="error" sx={{ fontSize: 12 }}>
              {t.chatImageDownloadError}
            </Typography>
          )}
        </Box>
      ))}
    </Box>
  );
}

// A save button for a text: the one download control of tool results (MCP) and agent tool
// blocks, so both save the same way.
export function TextDownloadButton({
  t,
  filename,
  text,
  mime,
}: Readonly<{ t: Translation; filename: string; text: string; mime: string }>) {
  return (
    <Box sx={{ display: 'flex', justifyContent: 'flex-end', px: '8px' }}>
      <Tooltip title={t.chatDownloadToolResult}>
        <IconButton
          size="small"
          aria-label={t.chatDownloadToolResult}
          onClick={() => downloadText(filename, text, mime)}
        >
          <DownloadIcon fontSize="small" />
        </IconButton>
      </Tooltip>
    </Box>
  );
}

function ToolResultTextDownload({
  t,
  call,
  text,
}: Readonly<{ t: Translation; call: ChatToolCall; text: string }>) {
  const { extension, mime } = toolResultFile(text);
  return (
    <TextDownloadButton
      t={t}
      filename={toolDownloadName(call.serverSlug, call.tool, call.id, null, extension)}
      text={text}
      mime={mime}
    />
  );
}

// One tool call as a collapsible block: server, tool and arguments in the summary's body, and the
// result in a block of its own that is collapsed by default. A result's images (from
// `generate_image`, say) are shown inline right below the block, outside it, so they are seen
// without expanding anything: the model cannot repeat an image in its text, so the result is the
// only place it lives.
function ToolCallBlock({
  t,
  call,
  result,
  waiting,
  running,
}: Readonly<{
  t: Translation;
  call: ChatToolCall;
  result: ChatUiMessage | undefined;
  waiting: boolean;
  running: boolean;
}>) {
  const resultText = result ? textOf(result.content) : '';
  const images = result ? imageUrlsOf(result.content) : [];
  const files = result ? filePartsOf(result.content) : [];
  let status: string | null = null;
  if (result) status = toolOutcomeLabel(t, result.outcome ?? '', resultText);
  else if (waiting) status = t.chatToolCallWaiting;
  else if (running) status = t.chatToolCallRunning;
  return (
    <>
      <Box component="details" data-testid="tool-call" sx={blockSx}>
        <summary>
          {call.serverSlug} · {call.tool}
          {status !== null && (
            <Typography component="span" sx={{ ml: 1, color: 'var(--muted)', fontSize: 12 }}>
              {status}
            </Typography>
          )}
        </summary>
        <Typography sx={{ px: '12px', pt: 0.5, color: 'var(--muted)', fontSize: 12 }}>
          {t.chatToolCallArguments}
        </Typography>
        <Box component="pre" sx={preSx}>
          {argumentsText(call.arguments)}
        </Box>
        {result && (
          <Box
            component="details"
            data-testid="tool-result"
            sx={{ m: '0 8px 8px', '& > summary': { cursor: 'pointer', p: '4px 4px' } }}
          >
            <summary>{t.chatToolCallResult}</summary>
            {resultText !== '' ? (
              <>
                <ToolResultTextDownload t={t} call={call} text={resultText} />
                <Box component="pre" sx={preSx}>
                  {resultText}
                </Box>
              </>
            ) : (
              images.length === 0 &&
              files.length === 0 && (
                <Typography sx={{ p: '4px 12px', color: 'var(--muted)', fontSize: 12 }}>
                  {t.chatToolCallNoResult}
                </Typography>
              )
            )}
          </Box>
        )}
      </Box>
      <ToolResultImages t={t} call={call} images={images} />
      <ToolResultFiles t={t} files={files} />
    </>
  );
}

// The Allow / Deny controls of the calls a chat waits for, with "always allow in this chat", and
// the button that sends the decisions. A call without an answer counts as denied on the gateway,
// so each one is asked: the button waits until every call is answered, unless "always allow" is
// on, which allows every call left open.
function ApprovalControls({
  t,
  calls,
  onAnswer,
}: Readonly<{
  t: Translation;
  calls: ChatToolCall[];
  onAnswer: (
    decisions: { call_id: string; allow: boolean }[],
    alwaysAllow: boolean,
  ) => Promise<void> | void;
}>) {
  const [decided, setDecided] = useState<Record<string, boolean>>({});
  const [always, setAlways] = useState(false);
  const [sending, setSending] = useState(false);
  const complete = always || calls.every((c) => decided[c.id] !== undefined);

  async function submit() {
    setSending(true);
    try {
      await onAnswer(
        calls.map((c) => ({ call_id: c.id, allow: decided[c.id] ?? always })),
        always,
      );
    } finally {
      setSending(false);
    }
  }

  return (
    <Box
      role="group"
      aria-label={t.chatApprovalTitle}
      data-testid="tool-approval"
      sx={{
        mt: 1.25,
        p: '10px 12px',
        border: '1px solid var(--brand-primary)',
        borderRadius: '8px',
        display: 'grid',
        gap: 1,
      }}
    >
      <Typography sx={{ fontWeight: 700, fontSize: 13 }}>{t.chatApprovalTitle}</Typography>
      <Typography sx={{ color: 'var(--muted)', fontSize: 12 }}>
        {always ? t.chatApprovalHintAlways : t.chatApprovalHint}
      </Typography>
      {calls.map((call) => (
        <Stack
          key={call.id}
          direction="row"
          sx={{ alignItems: 'center', flexWrap: 'wrap', gap: 1 }}
          role="group"
          aria-label={`${call.serverSlug} · ${call.tool}`}
        >
          <Typography sx={{ flex: '1 1 auto', fontSize: 13 }}>
            {call.serverSlug} · {call.tool}
          </Typography>
          <Button
            size="small"
            variant={decided[call.id] === true ? 'contained' : 'outlined'}
            aria-pressed={decided[call.id] === true}
            onClick={() => setDecided((d) => ({ ...d, [call.id]: true }))}
          >
            {t.chatApprovalAllow}
          </Button>
          <Button
            size="small"
            color="error"
            variant={decided[call.id] === false ? 'contained' : 'outlined'}
            aria-pressed={decided[call.id] === false}
            onClick={() => setDecided((d) => ({ ...d, [call.id]: false }))}
          >
            {t.chatApprovalDeny}
          </Button>
        </Stack>
      ))}
      <FormControlLabel
        control={<Checkbox size="small" checked={always} onChange={(_, v) => setAlways(v)} />}
        label={t.chatToolsAlwaysAllow}
      />
      <Box>
        <Button
          size="small"
          variant="contained"
          disabled={!complete || sending}
          onClick={() => void submit()}
        >
          {t.chatApprovalSubmit}
        </Button>
      </Box>
    </Box>
  );
}

// The tool calls of one assistant turn: a collapsible block per call and, while the turn waits for
// the user (`pendingApproval`), the approval controls for the waiting calls. `results` are the tool
// messages that answer the turn's calls, in any order; `running` is whether the run is live (a call
// without a result is then still being executed).
export function ToolCallBlocks({
  t,
  calls,
  results,
  pendingApproval,
  running,
  onApprove,
}: Readonly<{
  t: Translation;
  calls: ChatToolCall[];
  results: ChatUiMessage[];
  pendingApproval?: string[];
  running: boolean;
  onApprove?: (
    decisions: { call_id: string; allow: boolean }[],
    alwaysAllow: boolean,
  ) => Promise<void> | void;
}>) {
  const byId = new Map<string, ChatUiMessage>();
  for (const r of results) if (r.toolCallId) byId.set(r.toolCallId, r);
  const waitingIds = new Set(pendingApproval ?? []);
  const waitingCalls = calls.filter((c) => waitingIds.has(c.id) && !byId.has(c.id));
  return (
    <>
      {calls.map((call) => (
        <ToolCallBlock
          key={call.id}
          t={t}
          call={call}
          result={byId.get(call.id)}
          waiting={waitingIds.has(call.id)}
          running={running}
        />
      ))}
      {waitingCalls.length > 0 && onApprove && (
        <ApprovalControls t={t} calls={waitingCalls} onAnswer={onApprove} />
      )}
    </>
  );
}
