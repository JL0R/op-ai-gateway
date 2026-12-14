// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Turns an editor position into a completion: debounce, one request in flight,
// a typing-through cache and error throttling. Pure module: no `vscode` import,
// the provider (Task 8) wraps it.
import { type GatewayClient, type GatewayModel, errorText } from '../gatewayClient';
import { asObject, asString, bodyLines } from '../wires/common';
import { WIRES } from '../wires';
import { type CompletionContext, extractContext } from './context';
import { cleanCompletion } from './postprocess';
import { CHAT_MAX_TOKENS, FIM_MAX_TOKENS, chatRequest, fimRequest } from './requests';

export { COMPLETION_SYSTEM_PROMPT } from './requests';

const MAX_PREFIX_CHARS = 6000;
const MAX_SUFFIX_CHARS = 2000;
const CHARS_PER_TOKEN = 3;
const DEFAULT_DEBOUNCE_MS = 250;
const ERROR_THROTTLE_MS = 60_000;

/**
 * The code of a non-2xx the gateway relayed from the completions upstream (a
 * Copilot proxy or an inference server with its own API key). Its 401 is the
 * upstream's credentials, not the gateway token: no sign-in prompt, no latch.
 */
const UPSTREAM_ERROR_CODE = 'completions.upstream_error';

export const NOT_FIM_CAPABLE_MESSAGE =
  'The selected completion model is not (or no longer) FIM-capable.';

export interface EngineDeps {
  /**
   * A client for the stored credentials, undefined when signed out. Must return
   * a stable instance per credential set: a different instance means the
   * credentials changed and lifts the 401 latch.
   */
  client(): Promise<GatewayClient | undefined>;
  /** The selected completion model, undefined when off or gone. */
  model(): GatewayModel | undefined;
  /** The gateway rejected the token (a 401 not relayed from the upstream). Must not block. */
  onUnauthorized(): void;
  /** A failure worth showing; called at most once a minute per message. */
  onError(message: string): void;
  /** The gateway answered 2xx to a call that was not aborted (even with an empty answer). */
  onSuccess?(): void;
  debounceMs?: number;
  sleep?(ms: number, signal: AbortSignal): Promise<void>;
  now?(): number;
}

export interface EngineRequest {
  text: string;
  offset: number;
  path: string;
  languageId: string;
  /** Triggered by the user (no debounce). */
  explicit: boolean;
}

function defaultSleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal.aborted) return resolve();
    const done = (): void => {
      clearTimeout(timer);
      signal.removeEventListener('abort', done);
      resolve();
    };
    const timer = setTimeout(done, ms);
    signal.addEventListener('abort', done, { once: true });
  });
}

/** The `error.code` of a gateway error payload, '' when there is none. */
async function errorCode(res: Response): Promise<string> {
  try {
    return asString(asObject(asObject(JSON.parse(await res.text())).error).code);
  } catch {
    return '';
  }
}

interface CacheEntry {
  modelId: string;
  path: string;
  prefix: string;
  completion: string;
}

export class CompletionEngine {
  private current: AbortController | undefined;
  private cache: CacheEntry | undefined;
  private latch: { modelId: string; client: GatewayClient } | undefined;
  private readonly lastReported = new Map<string, number>();

  constructor(private readonly deps: EngineDeps) {}

  /** Aborts the request in flight. */
  dispose(): void {
    this.current?.abort();
  }

  async complete(req: EngineRequest, signal: AbortSignal): Promise<string | undefined> {
    this.current?.abort();
    const ctrl = new AbortController();
    this.current = ctrl;
    const onAbort = (): void => ctrl.abort();
    signal.addEventListener('abort', onAbort, { once: true });
    if (signal.aborted) ctrl.abort();
    try {
      return await this.run(req, ctrl);
    } finally {
      signal.removeEventListener('abort', onAbort);
      if (this.current === ctrl) this.current = undefined;
      ctrl.abort(); // releases the connection when the body was not read to the end
    }
  }

  private async run(req: EngineRequest, ctrl: AbortController): Promise<string | undefined> {
    const model = this.deps.model();
    if (!model) return undefined;
    const rawPrefix = req.text.slice(0, req.offset);
    const hit = this.fromCache(model, rawPrefix, req.path);
    if (hit !== undefined) return cleanCompletion(hit, this.contextFor(model, req));

    if (!req.explicit) {
      const sleep = this.deps.sleep ?? defaultSleep;
      await sleep(this.deps.debounceMs ?? DEFAULT_DEBOUNCE_MS, ctrl.signal);
    }
    if (ctrl.signal.aborted) return undefined;

    const client = await this.deps.client();
    if (!client || ctrl.signal.aborted) return undefined;
    if (this.latch) {
      if (this.latch.modelId === model.id && this.latch.client === client) return undefined;
      this.latch = undefined;
    }

    const ctx = this.contextFor(model, req);
    const wireReq = model.fim
      ? fimRequest(model, ctx)
      : chatRequest(model, ctx, { path: req.path, languageId: req.languageId });

    let raw: string | undefined;
    try {
      let res: Response;
      try {
        res = await client.request(wireReq.path, {
          method: 'POST',
          headers: {
            'Content-Type': 'application/json',
            Accept: model.fim ? 'application/json' : 'text/event-stream',
          },
          body: JSON.stringify(wireReq.body),
          signal: ctrl.signal,
        });
      } catch {
        if (ctrl.signal.aborted) return undefined;
        this.report(client.redact('Gateway unreachable'));
        return undefined;
      }
      if (!res.ok) {
        if (ctrl.signal.aborted) return undefined;
        if (res.status === 401 && (await errorCode(res.clone())) !== UPSTREAM_ERROR_CODE) {
          this.latch = { modelId: model.id, client };
          this.deps.onUnauthorized();
        } else if (
          model.fim &&
          res.status === 404 &&
          (await errorCode(res.clone())) === 'routing.model_not_capable'
        ) {
          this.report(NOT_FIM_CAPABLE_MESSAGE);
        } else {
          this.report(`Completion request failed: ${client.redact(await errorText(res))}`);
        }
        return undefined;
      }
      raw = model.fim ? await readFim(res) : await readChat(model, res, ctrl.signal);
    } catch (e) {
      if (ctrl.signal.aborted) return undefined;
      const message = e instanceof Error ? e.message : String(e);
      this.report(`Completion request failed: ${client.redact(message)}`);
      return undefined;
    }
    if (ctrl.signal.aborted) return undefined;
    this.deps.onSuccess?.();
    const completion = cleanCompletion(raw, ctx, { chat: !model.fim });
    if (completion === undefined) return undefined;
    this.cache = { modelId: model.id, path: req.path, prefix: rawPrefix, completion };
    return completion;
  }

  private contextFor(model: GatewayModel, req: EngineRequest): CompletionContext {
    const maxTokens = model.fim ? FIM_MAX_TOKENS : CHAT_MAX_TOKENS;
    return extractContext(req.text, req.offset, {
      maxPrefixChars: MAX_PREFIX_CHARS,
      maxSuffixChars: MAX_SUFFIX_CHARS,
      maxPromptChars:
        model.contextLength === undefined
          ? undefined
          : Math.max(0, (model.contextLength - maxTokens) * CHARS_PER_TOKEN),
    });
  }

  private fromCache(model: GatewayModel, prefix: string, path: string): string | undefined {
    const c = this.cache;
    if (c?.modelId !== model.id || c.path !== path || !prefix.startsWith(c.prefix))
      return undefined;
    const typed = prefix.slice(c.prefix.length);
    if (typed === '' || typed.length >= c.completion.length || !c.completion.startsWith(typed)) {
      return undefined;
    }
    return c.completion.slice(typed.length);
  }

  private report(message: string): void {
    const now = (this.deps.now ?? Date.now)();
    const last = this.lastReported.get(message);
    if (last !== undefined && now - last < ERROR_THROTTLE_MS) return;
    for (const [m, at] of this.lastReported) {
      if (now - at >= ERROR_THROTTLE_MS) this.lastReported.delete(m);
    }
    this.lastReported.set(message, now);
    this.deps.onError(message);
  }
}

async function readFim(res: Response): Promise<string> {
  const choices = asObject(await res.json()).choices;
  return asString(asObject(Array.isArray(choices) ? choices[0] : undefined).text);
}

async function readChat(model: GatewayModel, res: Response, signal: AbortSignal): Promise<string> {
  if (!res.body) throw new Error('Gateway sent an empty response.');
  let out = '';
  for await (const ev of WIRES[model.wire].parseStream(bodyLines(res.body), signal)) {
    if (ev.kind === 'text') out += ev.text;
  }
  return out;
}
