// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import type { GatewayModel } from '../../src/gatewayClient';
import type { ChatTurn } from '../../src/wires/common';

/** The SSE text of test/fixtures/<name>. */
export const fixture = (name: string): string =>
  readFileSync(join(__dirname, '..', 'fixtures', name), 'utf8');

/** The recorded Copilot CLI request body of the gateway's testdata for one wire. */
export const copilotRequest = (wire: string): Record<string, unknown> =>
  JSON.parse(
    readFileSync(
      join(
        __dirname,
        '..',
        '..',
        '..',
        'gateway/backend/internal/gateway/testdata/copilot_cli',
        `${wire}_request.json`,
      ),
      'utf8',
    ),
  );

/** Raw lines of an SSE text, as the provider hands them to parseStream. */
export async function* linesOf(text: string): AsyncGenerator<string> {
  for (const line of text.split('\n')) yield line;
}

/** Yields the given lines, then never yields or ends (a stalled connection). */
export async function* stallAfter(lines: string[]): AsyncGenerator<string> {
  yield* lines;
  await new Promise(() => {});
}

export async function collect<T>(it: AsyncIterable<T>): Promise<T[]> {
  const out: T[] = [];
  for await (const v of it) out.push(v);
  return out;
}

export const model = (over: Partial<GatewayModel> = {}): GatewayModel => ({
  id: 'model-x',
  name: 'Model X',
  wire: 'messages',
  kind: 'chat',
  fim: false,
  vision: true,
  reasoning: true,
  ...over,
});

export const PNG = new Uint8Array([0x89, 0x50, 0x4e, 0x47]);
export const PNG_B64 = 'iVBORw==';

/** A signal that never aborts. */
export const never = new AbortController().signal;

export const user = (text: string): ChatTurn => ({ role: 'user', parts: [{ kind: 'text', text }] });
