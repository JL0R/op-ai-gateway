// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The wire adapters by name. Pure module: no `vscode` import.
import type { GatewayModel, Wire } from '../gatewayClient';
import type { ChatTurn, OutEvent, RequestOptions, ToolDef, WireRequest } from './common';
import * as chatCompletions from './chatCompletions';
import * as messages from './messages';
import * as responses from './responses';

export interface WireAdapter {
  buildRequest(
    model: GatewayModel,
    turns: ChatTurn[],
    tools: ToolDef[],
    opts: RequestOptions,
  ): WireRequest;
  parseStream(lines: AsyncIterable<string>, signal: AbortSignal): AsyncIterable<OutEvent>;
}

export const WIRES: Record<Wire, WireAdapter> = {
  messages,
  responses,
  chat_completions: chatCompletions,
};
