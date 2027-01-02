// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The chat document of an agent session on the client (spec §4). The server keeps the
// transcript (acphub/chatmap.go); this module is its frontend twin:
//
//   - mapUpdate / newAgentTurn apply an ACP session update to a turn exactly like the backend
//     mapping does (the shared golden fixtures in __fixtures__/agentUpdates.json pin both);
//   - agentMessagesOf reads the stored document, displayMessages lays the live turn over its
//     checkpointed tail;
//   - permissionOf / elicitationOf read the agent's request params, sessionInfoOf the
//     session-state updates (config options, mode, title, usage) that are no messages.

import type { FilePart } from '../shared/chatContent';

export type AgentToolCall = {
  id: string;
  title?: string;
  kind?: string;
  status?: string;
  // The ACP content array (or the compaction marker string), verbatim.
  content?: unknown;
  locations?: unknown;
};

export type AgentPlanEntry = { content: string; priority?: string; status?: string };

// One message of a turn, as the mapping builds it (the backend's AgentMessage).
export type AgentMessage = {
  role: 'assistant' | 'user';
  origin?: string;
  content: string;
  reasoning?: string;
  agent_tool_calls?: AgentToolCall[];
  plan?: AgentPlanEntry[];
};

export type AgentTurn = { messages: AgentMessage[] };

export function newAgentTurn(): AgentTurn {
  return { messages: [] };
}

type Obj = Record<string, unknown>;

function isObj(v: unknown): v is Obj {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

function present(v: unknown): boolean {
  return v !== undefined && v !== null;
}

// The text of a content block; a block that is not text is a short marker so the reader sees
// that something was there.
function blockText(raw: unknown): string | null {
  if (!isObj(raw) || typeof raw.type !== 'string' || raw.type === '') return null;
  if (raw.type === 'text') return typeof raw.text === 'string' ? raw.text : null;
  const label =
    (typeof raw.name === 'string' && raw.name) || (typeof raw.uri === 'string' && raw.uri) || '';
  return label ? `[${raw.type}: ${label}]` : `[${raw.type}]`;
}

// The turn's last message when it has the role (a user message: one from another frontend),
// or a new one.
function current(turn: AgentTurn, role: 'assistant' | 'user'): AgentMessage {
  const last = turn.messages.at(-1);
  if (last?.role === role) return last;
  const m: AgentMessage =
    role === 'user' ? { role, origin: 'acp', content: '' } : { role, content: '' };
  turn.messages.push(m);
  return m;
}

function applyToolCall(turn: AgentTurn, u: Obj): boolean {
  const id = u.toolCallId;
  if (typeof id !== 'string' || id === '') return false;
  let call: AgentToolCall | undefined;
  for (const m of turn.messages) {
    for (const c of m.agent_tool_calls ?? []) if (c.id === id) call = c;
  }
  if (!call) {
    const m = current(turn, 'assistant');
    call = { id };
    m.agent_tool_calls = [...(m.agent_tool_calls ?? []), call];
  }
  if (typeof u.title === 'string') call.title = u.title;
  if (typeof u.kind === 'string') call.kind = u.kind;
  if (typeof u.status === 'string') call.status = u.status;
  if (present(u.content)) call.content = u.content;
  if (present(u.locations)) call.locations = u.locations;
  return true;
}

// Applies one session update to the turn (mutating it) and reports whether it changed the
// messages: false for the session-state kinds and for updates it cannot read.
export function mapUpdate(turn: AgentTurn, raw: unknown): boolean {
  if (!isObj(raw)) return false;
  switch (raw.sessionUpdate) {
    case 'agent_message_chunk': {
      const text = blockText(raw.content);
      if (text === null) return false;
      current(turn, 'assistant').content += text;
      return true;
    }
    case 'agent_thought_chunk': {
      const text = blockText(raw.content);
      if (text === null) return false;
      const m = current(turn, 'assistant');
      m.reasoning = (m.reasoning ?? '') + text;
      return true;
    }
    case 'user_message_chunk': {
      const text = blockText(raw.content);
      if (text === null) return false;
      current(turn, 'user').content += text;
      return true;
    }
    case 'tool_call':
    case 'tool_call_update':
      return applyToolCall(turn, raw);
    case 'plan': {
      if (!Array.isArray(raw.entries)) return false;
      const entries = raw.entries as AgentPlanEntry[];
      const first = turn.messages.find((m) => m.role === 'assistant');
      (first ?? current(turn, 'assistant')).plan = entries;
      return true;
    }
    default:
      return false;
  }
}

export function buildTurn(updates: readonly unknown[]): AgentTurn {
  const turn = newAgentTurn();
  for (const u of updates) mapUpdate(turn, u);
  return turn;
}

// ---- the stored document ----

export type AgentMessageStatus = 'pending' | 'complete' | 'canceled' | 'error' | 'interrupted';

// One message of the stored (or live) agent chat, as the transcript shows it.
export type AgentDocMessage = {
  id: string;
  role: 'assistant' | 'user';
  turnId: string;
  origin?: string;
  content: string;
  reasoning?: string;
  toolCalls?: AgentToolCall[];
  plan?: AgentPlanEntry[];
  status?: string;
  stopReason?: string;
  error?: string;
  // Set on the divider message a new session leaves in the chat: the new session's id.
  divider?: string;
  // On a divider: how the new session picked the conversation up (absent = not stated).
  resume?: 'state' | 'transcript' | 'none';
};

function str(v: unknown): string {
  return typeof v === 'string' ? v : '';
}

// The messages of a chat content document ({settings, messages}); roles other than user and
// assistant (a tool message has no place in an agent chat) are left out.
export function agentMessagesOf(content: unknown): AgentDocMessage[] {
  const raw = isObj(content) && Array.isArray(content.messages) ? content.messages : [];
  const out: AgentDocMessage[] = [];
  raw.forEach((m, i) => {
    if (!isObj(m) || (m.role !== 'user' && m.role !== 'assistant')) return;
    const msg: AgentDocMessage = {
      id: str(m.id) || `agent_${i}`,
      role: m.role,
      turnId: str(m.turn_id),
      content: typeof m.content === 'string' ? m.content : '',
    };
    if (str(m.origin)) msg.origin = str(m.origin);
    if (str(m.reasoning)) msg.reasoning = str(m.reasoning);
    if (Array.isArray(m.agent_tool_calls) && m.agent_tool_calls.length > 0) {
      msg.toolCalls = m.agent_tool_calls as AgentToolCall[];
    }
    if (Array.isArray(m.plan) && m.plan.length > 0) msg.plan = m.plan as AgentPlanEntry[];
    if (str(m.status)) msg.status = str(m.status);
    if (str(m.stop_reason)) msg.stopReason = str(m.stop_reason);
    if (str(m.error)) msg.error = str(m.error);
    if (str(m.agent_session_divider)) msg.divider = str(m.agent_session_divider);
    if (
      m.agent_resume === 'state' ||
      m.agent_resume === 'transcript' ||
      m.agent_resume === 'none'
    ) {
      msg.resume = m.agent_resume;
    }
    out.push(msg);
  });
  return out;
}

// The transcript to show: the stored messages, with the live turn laid over the tail the
// stored document checkpointed of it (everything after the live turn's prompt message). The
// live turn's own messages are pending, the last assistant one carries the live status.
export function displayMessages(doc: AgentDocMessage[], live: AgentTurn | null): AgentDocMessage[] {
  if (!live) return doc;
  let promptAt = -1;
  for (let i = doc.length - 1; i >= 0; i--) {
    if (doc[i].role === 'user' && doc[i].turnId !== '' && doc[i].id === doc[i].turnId) {
      promptAt = i;
      break;
    }
  }
  const base = promptAt >= 0 ? doc.slice(0, promptAt + 1) : doc;
  const turnId = promptAt >= 0 ? doc[promptAt].turnId : '';
  const tail = live.messages.map((m, i): AgentDocMessage => ({
    id: `live_${turnId}_${i}`,
    role: m.role,
    turnId,
    origin: m.origin,
    content: m.content,
    reasoning: m.reasoning,
    toolCalls: m.agent_tool_calls,
    plan: m.plan,
    status: 'pending',
  }));
  return [...base, ...tail];
}

// ---- the agent's requests ----

export type PermissionOption = { optionId: string; name: string; kind: string };

export type PermissionRequest = {
  toolCallId: string;
  title: string;
  kind: string;
  options: PermissionOption[];
  // A gateway MCP approval (_meta["op-ai-gateway"].source = "mcp"): the tool call is titled
  // "<server>: <tool>".
  mcp: boolean;
  rawInput?: unknown;
};

export function permissionOf(params: unknown): PermissionRequest {
  const p = isObj(params) ? params : {};
  const call = isObj(p.toolCall) ? p.toolCall : {};
  const meta = isObj(p._meta) && isObj(p._meta['op-ai-gateway']) ? p._meta['op-ai-gateway'] : {};
  const options: PermissionOption[] = [];
  if (Array.isArray(p.options)) {
    for (const o of p.options) {
      if (isObj(o) && str(o.optionId)) {
        options.push({ optionId: str(o.optionId), name: str(o.name), kind: str(o.kind) });
      }
    }
  }
  return {
    toolCallId: str(call.toolCallId),
    title: str(call.title),
    kind: str(call.kind),
    options,
    mcp: meta.source === 'mcp',
    rawInput: call.rawInput,
  };
}

export type ElicitationFieldType = 'string' | 'number' | 'boolean' | 'enum';

export type ElicitationField = {
  key: string;
  type: ElicitationFieldType;
  title: string;
  description: string;
  required: boolean;
  // The choices of an enum field: the value sent and the label shown.
  options: { value: string; label: string }[];
};

export type ElicitationRequest = { message: string; fields: ElicitationField[] };

function fieldOf(key: string, schema: unknown, required: boolean): ElicitationField {
  const s = isObj(schema) ? schema : {};
  const base = { key, title: str(s.title) || key, description: str(s.description), required };
  let options: { value: string; label: string }[] = [];
  if (Array.isArray(s.enum)) {
    options = s.enum
      .filter((v): v is string => typeof v === 'string')
      .map((v) => ({ value: v, label: v }));
  } else if (Array.isArray(s.oneOf)) {
    for (const o of s.oneOf) {
      if (isObj(o) && typeof o.const === 'string') {
        options.push({ value: o.const, label: str(o.title) || o.const });
      }
    }
  }
  if (options.length > 0) return { ...base, type: 'enum', options };
  if (s.type === 'number' || s.type === 'integer') return { ...base, type: 'number', options };
  if (s.type === 'boolean') return { ...base, type: 'boolean', options };
  return { ...base, type: 'string', options };
}

// The simple form of a form-mode elicitation: one field per property of the requested schema,
// the kinds string, number, boolean and enum (anything else is a text field).
export function elicitationOf(params: unknown): ElicitationRequest {
  const p = isObj(params) ? params : {};
  const schema = isObj(p.requestedSchema) ? p.requestedSchema : {};
  const props = isObj(schema.properties) ? schema.properties : {};
  const required = new Set(
    Array.isArray(schema.required) ? schema.required.filter((r) => typeof r === 'string') : [],
  );
  return {
    message: str(p.message),
    fields: Object.keys(props).map((k) => fieldOf(k, props[k], required.has(k))),
  };
}

// ---- tool content ----

// A unified diff of one diff content item. A new file (no old text) is all additions.
export function diffText(item: {
  path?: string;
  oldText?: string | null;
  newText?: string;
}): string {
  const path = item.path ?? '';
  const oldLines = item.oldText ? item.oldText.split('\n') : [];
  const newLines = (item.newText ?? '').split('\n');
  const out = [`--- ${path}`, `+++ ${path}`];
  for (const line of lineDiff(oldLines, newLines)) out.push(line);
  return out.join('\n');
}

// A line diff (the common lines as " x", removals "-x", additions "+x") by longest common
// subsequence; a pair too large for the table is shown as a whole removal and addition.
function lineDiff(a: string[], b: string[]): string[] {
  if (a.length * b.length > 4_000_000) return [...a.map((l) => `-${l}`), ...b.map((l) => `+${l}`)];
  const lcs: number[][] = Array.from({ length: a.length + 1 }, () =>
    new Array<number>(b.length + 1).fill(0),
  );
  for (let i = a.length - 1; i >= 0; i--) {
    for (let j = b.length - 1; j >= 0; j--) {
      lcs[i][j] = a[i] === b[j] ? lcs[i + 1][j + 1] + 1 : Math.max(lcs[i + 1][j], lcs[i][j + 1]);
    }
  }
  const out: string[] = [];
  let i = 0;
  let j = 0;
  while (i < a.length && j < b.length) {
    if (a[i] === b[j]) {
      out.push(` ${a[i]}`);
      i++;
      j++;
    } else if (lcs[i + 1][j] >= lcs[i][j + 1]) out.push(`-${a[i++]}`);
    else out.push(`+${b[j++]}`);
  }
  while (i < a.length) out.push(`-${a[i++]}`);
  while (j < b.length) out.push(`+${b[j++]}`);
  return out;
}

// The text a tool call's content shows: text blocks as they are, a diff as a unified diff, a
// terminal as its marker. The compaction marker (a string) passes through.
export function toolContentText(content: unknown): string {
  if (typeof content === 'string') return content;
  if (!Array.isArray(content)) return '';
  const parts: string[] = [];
  for (const item of content) {
    const text = toolContentItemText(item);
    if (text) parts.push(text);
  }
  return parts.join('\n\n');
}

// The text of one tool content item ('' for one that shows nothing).
function toolContentItemText(item: unknown): string {
  if (!isObj(item)) return '';
  switch (item.type) {
    case 'diff':
      return diffText({
        path: str(item.path),
        oldText: typeof item.oldText === 'string' ? item.oldText : null,
        newText: str(item.newText),
      });
    case 'terminal':
      return terminalMarker(str(item.terminalId));
    case 'content':
      return blockText(item.content) ?? '';
    default:
      return blockText(item) ?? '';
  }
}

// The marker a terminal content item shows: "[terminal: <id>]", or "[terminal]" without
// an id.
function terminalMarker(id: string): string {
  return id ? `[terminal: ${id}]` : '[terminal]';
}

// A file the gateway kept in the chat for a tool call of the agent: the reference line the
// agent got instead of the bytes (portal FileRefLine, `[file blob_<id> "<name>" <mime> <n>
// bytes]`), or for an image the line next to the picture (portal ImageRefLine,
// `[image blob_<id>]`). Each line stands alone in the tool's text.
const fileRefLine = /^\[file (blob_[0-9a-f]{32}) "([^"]*)" (\S+) (\d+) bytes\]$/;
const imageRefLine = /^\[image (blob_[0-9a-f]{32})\]$/;

// The files a tool call's text names by their reference lines, as file parts of the chat's
// blob endpoint (which serves a blob to whoever may read its chat), in order and each once.
// The text itself is left as it is: the lines are what the agent read.
export function agentToolFiles(text: string): FilePart[] {
  const out: FilePart[] = [];
  const seen = new Set<string>();
  for (const raw of text.split('\n')) {
    const line = raw.trim();
    const file = fileRefLine.exec(line);
    const image = file ? null : imageRefLine.exec(line);
    const id = file?.[1] ?? image?.[1];
    if (!id || seen.has(id)) continue;
    seen.add(id);
    const url = `/api/portal/chat-blobs/${id}`;
    out.push(
      file
        ? {
            type: 'file',
            file: { url, name: file[2], mime_type: file[3], size: Number(file[4]) },
          }
        : { type: 'file', file: { url } },
    );
  }
  return out;
}

// Whether the content holds a diff (saved under a .diff name).
export function hasDiff(content: unknown): boolean {
  return Array.isArray(content) && content.some((c) => isObj(c) && c.type === 'diff');
}

// ---- session state ----

export type ConfigChoice = { value: string; name: string };

export type ConfigOption = {
  id: string;
  name: string;
  category: string;
  currentValue: string;
  choices: ConfigChoice[];
};

export type AgentSessionInfo = {
  configOptions: ConfigOption[];
  title: string;
  usage: { used: number; size: number } | null;
};

export const emptySessionInfo: AgentSessionInfo = { configOptions: [], title: '', usage: null };

export function configOptionsOf(raw: unknown): ConfigOption[] {
  if (!Array.isArray(raw)) return [];
  const out: ConfigOption[] = [];
  for (const o of raw) {
    if (!isObj(o) || !str(o.id)) continue;
    const choices: ConfigChoice[] = [];
    const collect = (list: unknown) => {
      if (!Array.isArray(list)) return;
      for (const c of list) {
        if (!isObj(c)) continue;
        if (Array.isArray(c.options)) collect(c.options);
        else if (typeof c.value === 'string')
          choices.push({ value: c.value, name: str(c.name) || c.value });
      }
    };
    collect(o.options);
    out.push({
      id: str(o.id),
      name: str(o.name) || str(o.id),
      category: str(o.category),
      currentValue: typeof o.currentValue === 'string' ? o.currentValue : '',
      choices,
    });
  }
  return out;
}

// The session info after one session-state update (the same object when the update is none).
export function sessionInfoOf(prev: AgentSessionInfo, raw: unknown): AgentSessionInfo {
  if (!isObj(raw)) return prev;
  switch (raw.sessionUpdate) {
    case 'config_option_update':
      return { ...prev, configOptions: configOptionsOf(raw.configOptions) };
    case 'current_mode_update': {
      const mode = str(raw.currentModeId);
      if (!mode) return prev;
      return {
        ...prev,
        configOptions: prev.configOptions.map((o) =>
          o.category === 'mode' || o.id === 'mode' ? { ...o, currentValue: mode } : o,
        ),
      };
    }
    case 'session_info_update':
      return typeof raw.title === 'string' ? { ...prev, title: raw.title } : prev;
    case 'usage_update':
      return typeof raw.used === 'number' && typeof raw.size === 'number'
        ? { ...prev, usage: { used: raw.used, size: raw.size } }
        : prev;
    default:
      return prev;
  }
}
