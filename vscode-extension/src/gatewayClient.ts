// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Gateway model list. Pure module: no `vscode` import.
import type { Credentials } from './auth';

export type Wire = 'messages' | 'responses' | 'chat_completions';

export interface GatewayModel {
  id: string;
  name: string;
  /** Never used for a completion row (placeholder chat_completions). */
  wire: Wire;
  /** `completion` rows (Copilot ghost-text models) are not chat models. */
  kind: 'chat' | 'completion';
  /** The row's capabilities.fim: the model takes fill-in-the-middle prompts. */
  fim: boolean;
  contextLength?: number;
  vision: boolean;
  reasoning: boolean;
  /** The row's reasoning.levels, in listing order; absent when it has none. */
  reasoningLevels?: string[];
  /** The row's reasoning.default when it is one of the levels. */
  reasoningDefault?: string;
}

export const NO_WIRE_WARNING =
  'For some models the gateway reports no known protocol; they are called over Chat Completions.';

export interface GatewayRequestInit {
  method?: string;
  headers?: Record<string, string>;
  body?: string;
  signal?: AbortSignal;
}

type Row = Record<string, unknown>;

const isWire = (v: unknown): v is Wire =>
  v === 'messages' || v === 'responses' || v === 'chat_completions';

// native_api when known. A model without a native wire is called on
// chat_completions when api offers it (the gateway then translates), else on
// the first known api entry (an anthropic-only row gets messages).
function pickWire(row: Row): Wire | undefined {
  if (isWire(row.native_api)) return row.native_api;
  const known = Array.isArray(row.api) ? row.api.filter(isWire) : [];
  return known.includes('chat_completions') ? 'chat_completions' : known[0];
}

const asRecord = (v: unknown): Row => (v && typeof v === 'object' ? (v as Row) : {});

export class GatewayClient {
  /** Warnings of the last listModels call. */
  warnings: string[] = [];
  /** Ids of the rows that fell back to chat_completions in the last call. */
  fallbackIds: string[] = [];

  constructor(
    private readonly creds: Credentials,
    private readonly fetchImpl: typeof fetch = fetch,
  ) {}

  /**
   * Sends a request to a gateway path. The token goes only into the
   * Authorization header; transport errors (including aborts) propagate.
   */
  request(path: string, init: GatewayRequestInit = {}): Promise<Response> {
    return this.fetchImpl(`${this.creds.url}${path}`, {
      ...init,
      headers: { ...init.headers, Authorization: `Bearer ${this.creds.token}` },
    });
  }

  /** The text with every occurrence of the token replaced. */
  redact(text: string): string {
    return this.creds.token ? text.split(this.creds.token).join('***') : text;
  }

  async listModels(): Promise<GatewayModel[]> {
    this.warnings = [];
    this.fallbackIds = [];
    let res: Response;
    try {
      res = await this.fetchImpl(`${this.creds.url}/v1/models?flavors=all`, {
        headers: { Authorization: `Bearer ${this.creds.token}`, Accept: 'application/json' },
      });
    } catch {
      throw new Error('Gateway unreachable');
    }
    if (!res.ok) throw new Error(`Gateway answered HTTP ${res.status}`);
    let body: unknown;
    try {
      body = await res.json();
    } catch {
      throw new Error('Gateway returned an unreadable model list');
    }
    const rows = Array.isArray(body) ? body : asRecord(body).data;
    if (!Array.isArray(rows)) throw new Error('Gateway returned an unreadable model list');

    const seen = new Set<string>();
    const models: GatewayModel[] = [];
    for (const raw of rows) {
      const row = asRecord(raw);
      const id = typeof row.id === 'string' ? row.id : '';
      const kind = !('kind' in row) || row.kind === 'chat' ? 'chat' : row.kind;
      if (!id || seen.has(id) || row.original_model_id != null) continue;
      if (kind !== 'chat' && kind !== 'completion') continue;
      seen.add(id);
      let wire = kind === 'chat' ? pickWire(row) : undefined;
      if (!wire) {
        wire = 'chat_completions';
        if (kind === 'chat') this.fallbackIds.push(id);
      }
      models.push(toModel(row, id, wire, kind));
    }
    if (this.fallbackIds.length > 0) this.warnings.push(NO_WIRE_WARNING);
    return models;
  }
}

function toModel(row: Row, id: string, wire: Wire, kind: 'chat' | 'completion'): GatewayModel {
  const caps = asRecord(row.capabilities);
  const reasoning = asRecord(row.reasoning);
  const levels = Array.isArray(reasoning.levels)
    ? reasoning.levels.filter((l): l is string => typeof l === 'string' && l !== '')
    : [];
  const name =
    typeof row.display_name === 'string' && row.display_name
      ? row.display_name
      : typeof row.name === 'string' && row.name
        ? row.name
        : id;
  const model: GatewayModel = {
    id,
    name,
    wire,
    kind,
    fim: caps.fim === true,
    vision: caps.vision === true,
    reasoning: caps.reasoning === true || levels.length > 0,
  };
  if (levels.length > 0) {
    model.reasoningLevels = levels;
    const def = reasoning.default;
    if (typeof def === 'string' && levels.includes(def)) model.reasoningDefault = def;
  }
  const ctx = row.context_length;
  if (typeof ctx === 'number' && Number.isFinite(ctx) && ctx > 0) {
    model.contextLength = Math.trunc(ctx);
  }
  return model;
}

const MAX_ERROR_LENGTH = 500;

/** The gateway's error message of a failed response, else the HTTP status. */
export async function errorText(res: Response): Promise<string> {
  let message = '';
  try {
    const payload = asRecord(JSON.parse(await res.text()));
    const str = (v: unknown) => (typeof v === 'string' ? v : '');
    message = str(payload.error) || str(asRecord(payload.error).message) || str(payload.message);
  } catch {
    // not JSON: fall back to the status
  }
  if (message) return message.slice(0, MAX_ERROR_LENGTH);
  return `Gateway answered HTTP ${res.status}${res.statusText ? ` ${res.statusText}` : ''}`;
}
