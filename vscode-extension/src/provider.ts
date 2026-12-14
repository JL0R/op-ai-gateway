// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The language-model chat provider. Only types come from `vscode`: the part
// classes, roles and UI hooks are injected so the mapping runs under vitest.
import type * as vscode from 'vscode';
import { type GatewayClient, type GatewayModel, type Wire, errorText } from './gatewayClient';
import {
  type ChatTurn,
  type OutEvent,
  type Part,
  type ToolDef,
  type WireRequest,
  asObject,
  asString,
} from './wires/common';
import * as chatCompletions from './wires/chatCompletions';
import * as messages from './wires/messages';
import * as responses from './wires/responses';

export const FAMILY = 'op-ai-gateway';
export const DEFAULT_MAX_INPUT_TOKENS = 128000;
export const DEFAULT_MAX_OUTPUT_TOKENS = 16384;

interface WireAdapter {
  buildRequest(
    model: GatewayModel,
    turns: ChatTurn[],
    tools: ToolDef[],
    opts: { system?: string; effort?: string },
  ): WireRequest;
  parseStream(lines: AsyncIterable<string>, signal: AbortSignal): AsyncIterable<OutEvent>;
}

const WIRES: Record<Wire, WireAdapter> = {
  messages,
  responses,
  chat_completions: chatCompletions,
};

// A class usable with instanceof, whatever its constructor parameters.
type Ctor<T> = abstract new (...args: never[]) => T;

type Metadata = { readonly [key: string]: unknown };

export interface PartClasses {
  Text: new (value: string) => { value: string };
  ToolCall: new (
    callId: string,
    name: string,
    input: object,
  ) => {
    callId: string;
    name: string;
    input: object;
  };
  ToolResult: Ctor<{ callId: string; content: readonly unknown[] }>;
  /** LanguageModelDataPart, when the running VS Code has it. */
  Data?: Ctor<{ mimeType: string; data: Uint8Array }>;
  /** LanguageModelThinkingPart, when the running VS Code has it. */
  Thinking?: new (
    value: string | string[],
    id?: string,
    metadata?: Metadata,
  ) => { value: string | string[]; id?: string; metadata?: Metadata };
}

/** LanguageModelChatMessageRole values; `system` when the runtime has it. */
export interface Roles {
  user: number;
  assistant: number;
  system?: number;
}

export interface ProviderDeps {
  parts: PartClasses;
  roles: Roles;
  /** A client for the stored credentials, undefined when signed out. */
  client(): Promise<GatewayClient | undefined>;
  /** Offers the sign-in: signed out, or the gateway answered 401. Must not block. */
  onUnauthorized(reason: 'signedOut' | 'rejected'): void;
  onDidChange: vscode.Event<void>;
}

// The shapes the provider reads; vscode's own types are assignable to them.
interface RequestMessage {
  readonly role: number;
  readonly content: ReadonlyArray<unknown>;
  readonly name?: string | undefined;
}
interface RequestOptions {
  readonly tools?: ReadonlyArray<{ name: string; description: string; inputSchema?: object }>;
  /** Not forwarded: the wire adapters send no tool_choice, so the model decides. */
  readonly toolMode?: number;
  /**
   * The values of the model's configurationSchema (proposed API chatProvider,
   * which VS Code honours without the proposal being enabled; older VS Code
   * leaves it unset).
   */
  readonly modelConfiguration?: { readonly [key: string]: unknown };
}
interface Cancellation {
  readonly isCancellationRequested: boolean;
  onCancellationRequested(listener: () => void): { dispose(): unknown };
}

/** The configurationSchema key of the reasoning effort, as Copilot's own models name it. */
export const EFFORT_KEY = 'reasoningEffort';

// The model info with the per-model configuration of the proposed chatProvider
// API, which @types/vscode 1.104 does not declare.
type ModelInfo = vscode.LanguageModelChatInformation & {
  readonly configurationSchema?: { readonly properties: Record<string, object> };
};

const levelLabel = (l: string): string => l.charAt(0).toUpperCase() + l.slice(1);

/**
 * The Effort Level setting of a model with reasoning levels: VS Code shows it
 * in the model picker (group navigation) and passes the choice as
 * modelConfiguration.reasoningEffort. The gateway's default is the default;
 * without one there is none, so a request names no effort until the user picks
 * one and the upstream default applies.
 */
function effortSchema(model: GatewayModel): ModelInfo['configurationSchema'] {
  const levels = model.reasoningLevels;
  if (!levels?.length) return undefined;
  const effort: Record<string, unknown> = {
    type: 'string',
    title: 'Effort Level',
    enum: levels,
    enumItemLabels: levels.map(levelLabel),
    group: 'navigation',
  };
  if (model.reasoningDefault) effort.default = model.reasoningDefault;
  return { properties: { [EFFORT_KEY]: effort } };
}

/** The chosen effort when it is one of the model's levels. */
function chosenEffort(model: GatewayModel, options: RequestOptions): string | undefined {
  const v = options.modelConfiguration?.[EFFORT_KEY];
  return typeof v === 'string' && model.reasoningLevels?.includes(v) ? v : undefined;
}

export function toModelInfo(model: GatewayModel): ModelInfo {
  const ctx = model.contextLength;
  const configurationSchema = effortSchema(model);
  return {
    id: model.id,
    name: model.name,
    family: FAMILY,
    version: '1',
    tooltip: `${model.id} (${model.wire})`,
    maxInputTokens: ctx ?? DEFAULT_MAX_INPUT_TOKENS,
    maxOutputTokens:
      ctx !== undefined ? Math.min(DEFAULT_MAX_OUTPUT_TOKENS, ctx) : DEFAULT_MAX_OUTPUT_TOKENS,
    capabilities: { toolCalling: true, imageInput: model.vision },
    ...(configurationSchema ? { configurationSchema } : {}),
  };
}

export class GatewayChatProvider implements vscode.LanguageModelChatProvider {
  readonly onDidChangeLanguageModelChatInformation: vscode.Event<void>;
  private models = new Map<string, GatewayModel>();
  private infos: ModelInfo[] = [];
  private key = '[]';

  constructor(private readonly deps: ProviderDeps) {
    this.onDidChangeLanguageModelChatInformation = deps.onDidChange;
  }

  /** Replaces the cached list; true when it changed. */
  setModels(all: GatewayModel[]): boolean {
    const models = all.filter((m) => m.kind === 'chat');
    const key = JSON.stringify(models);
    if (key === this.key) return false;
    this.key = key;
    this.models = new Map(models.map((m) => [m.id, m]));
    this.infos = models.map(toModelInfo);
    return true;
  }

  provideLanguageModelChatInformation(): ModelInfo[] {
    return this.infos;
  }

  async provideLanguageModelChatResponse(
    info: { readonly id: string },
    msgs: readonly RequestMessage[],
    options: RequestOptions,
    progress: vscode.Progress<vscode.LanguageModelResponsePart>,
    token: Cancellation,
  ): Promise<void> {
    const model = this.models.get(info.id);
    if (!model) throw new Error(`OP AI Gateway does not offer the model ${info.id}.`);
    const client = await this.deps.client();
    if (!client) {
      this.deps.onUnauthorized('signedOut');
      throw new Error('Not signed in to OP AI Gateway.');
    }
    if (token.isCancellationRequested) return;

    const { turns, system } = toChat(msgs, this.deps);
    const tools: ToolDef[] = (options.tools ?? []).map((t) => ({
      name: t.name,
      description: t.description,
      inputSchema: t.inputSchema ?? { type: 'object', properties: {} },
    }));
    const wire = WIRES[model.wire];
    const req = wire.buildRequest(model, turns, tools, {
      system,
      effort: chosenEffort(model, options),
    });

    const ctrl = new AbortController();
    const sub = token.onCancellationRequested(() => ctrl.abort());
    if (token.isCancellationRequested) ctrl.abort();
    try {
      let res: Response;
      try {
        res = await client.request(req.path, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', Accept: 'text/event-stream' },
          body: JSON.stringify(req.body),
          signal: ctrl.signal,
        });
      } catch {
        if (ctrl.signal.aborted) return;
        throw new Error('Gateway unreachable');
      }
      if (!res.ok) {
        const message = client.redact(await errorText(res));
        if (res.status === 401) this.deps.onUnauthorized('rejected');
        throw new Error(message);
      }
      if (!res.body) throw new Error('Gateway sent an empty response.');
      for await (const ev of wire.parseStream(bodyLines(res.body), ctrl.signal)) {
        if (ctrl.signal.aborted) return;
        const part = this.toResponsePart(ev);
        if (part) progress.report(part);
      }
    } catch (e) {
      if (ctrl.signal.aborted) return;
      throw e instanceof Error ? new Error(client.redact(e.message)) : e;
    } finally {
      sub.dispose();
      ctrl.abort(); // releases the connection when the wire ended before the body
    }
  }

  async provideTokenCount(
    _model: unknown,
    text: string | RequestMessage,
    _token?: unknown,
  ): Promise<number> {
    if (typeof text === 'string') return Math.ceil(text.length / 4);
    let chars = 0;
    for (const p of text.content) chars += partChars(p, this.deps.parts);
    return Math.ceil(chars / 4);
  }

  private toResponsePart(ev: OutEvent): vscode.LanguageModelResponsePart | undefined {
    const { Text, ToolCall, Thinking } = this.deps.parts;
    let part: object | undefined;
    switch (ev.kind) {
      case 'text':
        part = new Text(ev.text);
        break;
      case 'toolCall':
        part = new ToolCall(ev.id, ev.name, ev.input);
        break;
      case 'thinking':
        // The signature rides in the metadata so it comes back next turn.
        if (Thinking) {
          part = new Thinking(
            ev.text,
            undefined,
            ev.signature ? { signature: ev.signature } : undefined,
          );
        }
        break;
    }
    return part as vscode.LanguageModelResponsePart | undefined;
  }
}

/** Maps VS Code messages to wire-neutral turns; system messages become `system`. */
export function toChat(
  msgs: readonly RequestMessage[],
  deps: Pick<ProviderDeps, 'parts' | 'roles'>,
): { turns: ChatTurn[]; system?: string } {
  const { parts, roles } = deps;
  const turns: ChatTurn[] = [];
  const system: string[] = [];
  for (const m of msgs) {
    if (roles.system !== undefined && m.role === roles.system) {
      for (const p of m.content) if (p instanceof parts.Text && p.value) system.push(p.value);
      continue;
    }
    const mapped: Part[] = [];
    for (const p of m.content) {
      const part = toPart(p, parts);
      if (part) mapped.push(part);
    }
    if (mapped.length > 0) {
      turns.push({ role: m.role === roles.assistant ? 'assistant' : 'user', parts: mapped });
    }
  }
  return system.length > 0 ? { turns, system: system.join('\n\n') } : { turns };
}

function toPart(p: unknown, parts: PartClasses): Part | undefined {
  if (typeof p === 'string') return { kind: 'text', text: p };
  if (p instanceof parts.Text) return { kind: 'text', text: p.value };
  if (p instanceof parts.ToolCall) {
    return { kind: 'toolCall', id: p.callId, name: p.name, input: p.input };
  }
  if (p instanceof parts.ToolResult) {
    return { kind: 'toolResult', callId: p.callId, content: resultText(p.content, parts) };
  }
  if (parts.Data && p instanceof parts.Data) {
    if (!p.mimeType.toLowerCase().startsWith('image/')) return undefined;
    return { kind: 'image', mime: p.mimeType, data: p.data };
  }
  if (parts.Thinking && p instanceof parts.Thinking) {
    const text = Array.isArray(p.value) ? p.value.join('') : p.value;
    const signature = asString(asObject(p.metadata).signature);
    return signature ? { kind: 'thinking', text, signature } : { kind: 'thinking', text };
  }
  return undefined;
}

const isTextMime = (mime: string): boolean => {
  const m = mime.toLowerCase();
  return m.startsWith('text/') || m.endsWith('/json') || m.endsWith('+json');
};

// Text parts verbatim; text-like data decoded; any other part as JSON (binary
// data only as a mime/size summary).
function resultText(content: readonly unknown[], parts: PartClasses): string {
  return content
    .map((c) => {
      if (typeof c === 'string') return c;
      if (c instanceof parts.Text) return c.value;
      if (parts.Data && c instanceof parts.Data) {
        return isTextMime(c.mimeType)
          ? new TextDecoder().decode(c.data)
          : JSON.stringify({ mimeType: c.mimeType, bytes: c.data.byteLength });
      }
      const value = (c as { value?: unknown } | null)?.value;
      return JSON.stringify(value !== undefined ? value : c) ?? '';
    })
    .join('');
}

function partChars(p: unknown, parts: PartClasses): number {
  if (typeof p === 'string') return p.length;
  if (p instanceof parts.Text) return p.value.length;
  if (p instanceof parts.ToolCall) return JSON.stringify({ name: p.name, input: p.input }).length;
  if (p instanceof parts.ToolResult) return resultText(p.content, parts).length;
  if (parts.Thinking && p instanceof parts.Thinking) {
    return (Array.isArray(p.value) ? p.value.join('') : p.value).length;
  }
  return 0;
}

/** Splits a UTF-8 byte stream into lines; a trailing CR is dropped. */
export async function* bodyLines(body: ReadableStream<Uint8Array>): AsyncGenerator<string> {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buf = '';
  const strip = (l: string) => (l.endsWith('\r') ? l.slice(0, -1) : l);
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true });
      let nl: number;
      while ((nl = buf.indexOf('\n')) >= 0) {
        yield strip(buf.slice(0, nl));
        buf = buf.slice(nl + 1);
      }
    }
    buf += decoder.decode();
    if (buf) yield strip(buf);
  } finally {
    reader.cancel().catch(() => {});
  }
}
