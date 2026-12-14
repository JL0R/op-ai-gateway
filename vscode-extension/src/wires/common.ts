// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Wire-neutral chat types and the SSE plumbing every wire adapter shares.
// Pure module: no `vscode` import anywhere under src/wires/.

export type Part =
  | { kind: 'text'; text: string }
  | { kind: 'image'; mime: string; data: Uint8Array }
  | { kind: 'toolCall'; id: string; name: string; input: object }
  | { kind: 'toolResult'; callId: string; content: string }
  | { kind: 'thinking'; text: string; signature?: string };

export interface ChatTurn {
  role: 'user' | 'assistant';
  parts: Part[];
}

export interface ToolDef {
  name: string;
  description: string;
  inputSchema: object;
}

export type OutEvent =
  | { kind: 'text'; text: string }
  | { kind: 'toolCall'; id: string; name: string; input: object }
  | { kind: 'thinking'; text: string; signature?: string };

export interface RequestOptions {
  maxTokens?: number;
  system?: string;
  /** The reasoning effort the user picked, one of the model's levels. */
  effort?: string;
}

export interface WireRequest {
  path: string;
  body: object;
}

export interface SseEvent {
  /** The `event:` field, '' when the event has none. */
  event: string;
  /** The `data:` lines of the event, joined with '\n'. */
  data: string;
}

/**
 * Groups raw SSE lines into events. Comments and unknown fields are skipped,
 * CRLF is tolerated. An abort ends the iteration quietly, also while the source
 * is stalled or when the source rejects because of the abort.
 */
export async function* sseEvents(
  lines: AsyncIterable<string>,
  signal: AbortSignal,
): AsyncGenerator<SseEvent> {
  if (signal.aborted) return;
  const it = lines[Symbol.asyncIterator]();
  // One abort listener for the whole stream: it settles only the read that is
  // pending at that moment, so nothing accumulates per line.
  let wake: ((r: 'aborted') => void) | undefined;
  const onAbort = (): void => wake?.('aborted');
  signal.addEventListener('abort', onAbort, { once: true });
  let finished = false;
  let event = '';
  let data: string[] = [];
  try {
    for (;;) {
      let r: IteratorResult<string> | 'aborted';
      try {
        r = await new Promise<IteratorResult<string> | 'aborted'>((resolve, reject) => {
          wake = resolve;
          // A read still pending at abort may settle later; it is then ignored.
          it.next().then(resolve, reject);
        });
      } catch (err) {
        finished = true;
        if (signal.aborted) return;
        throw err;
      } finally {
        wake = undefined;
      }
      if (r === 'aborted' || signal.aborted) return;
      if (r.done) {
        finished = true;
        break;
      }
      const line = r.value.endsWith('\r') ? r.value.slice(0, -1) : r.value;
      if (line === '') {
        if (data.length > 0) {
          yield { event, data: data.join('\n') };
          if (signal.aborted) return;
        }
        event = '';
        data = [];
        continue;
      }
      if (line.startsWith(':')) continue;
      const colon = line.indexOf(':');
      const field = colon < 0 ? line : line.slice(0, colon);
      let value = colon < 0 ? '' : line.slice(colon + 1);
      if (value.startsWith(' ')) value = value.slice(1);
      if (field === 'event') event = value;
      else if (field === 'data') data.push(value);
    }
    if (data.length > 0) yield { event, data: data.join('\n') };
  } finally {
    signal.removeEventListener('abort', onAbort);
    // Release the source without waiting: a stalled source may never settle.
    if (!finished) void Promise.resolve(it.return?.()).catch(() => {});
  }
}

type Json = Record<string, unknown>;

/** Parses the JSON payload of a data line; throws a short error on garbage. */
export function parseEventData(data: string): Json {
  let v: unknown;
  try {
    v = JSON.parse(data);
  } catch {
    throw new Error(`Gateway sent an unreadable stream event: ${data.slice(0, 200)}`);
  }
  return asObject(v);
}

export const asObject = (v: unknown): Json =>
  v && typeof v === 'object' && !Array.isArray(v) ? (v as Json) : {};

export const asString = (v: unknown): string => (typeof v === 'string' ? v : '');

/**
 * Assembled tool-call arguments as an input object. Malformed or non-object
 * JSON yields {}: the tool then fails visibly and the agent retries.
 */
export function parseArgs(raw: string): object {
  try {
    return asObject(JSON.parse(raw));
  } catch {
    return {};
  }
}

/** The gateway's error message of an error payload, or a generic one. */
export function errorMessage(payload: Json): string {
  const err = payload.error;
  return (
    asString(err) ||
    asString(asObject(err).message) ||
    asString(payload.message) ||
    'The gateway reported a stream error.'
  );
}

export const base64 = (data: Uint8Array): string => Buffer.from(data).toString('base64');

export const dataUrl = (mime: string, data: Uint8Array): string =>
  `data:${mime};base64,${base64(data)}`;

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
