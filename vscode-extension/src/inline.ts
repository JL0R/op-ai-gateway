// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The InlineCompletionItemProvider around the engine. Only types come from
// `vscode`; the item constructor and the trigger kind are injected.
import type * as vscode from 'vscode';
import type { EngineRequest } from './completions/engine';

/** Copilot's semantics for `enable`: the language key, else "*", else on. */
export function isLanguageEnabled(enable: unknown, languageId: string): boolean {
  if (typeof enable !== 'object' || enable === null) return true;
  const map = enable as Record<string, unknown>;
  const own = map[languageId];
  if (typeof own === 'boolean') return own;
  const all = map['*'];
  return typeof all === 'boolean' ? all : true;
}

const SKIPPED_SCHEMES = new Set(['output', 'vscode-scm']);

export interface InlineDeps<Item> {
  engine: { complete(req: EngineRequest, signal: AbortSignal): Promise<string | undefined> };
  /** The `opAiGateway.completions.model` setting; '' is off. */
  modelId(): string;
  enable(): unknown;
  relativePath(uri: vscode.Uri): string;
  makeItem(text: string, position: vscode.Position): Item;
  /** InlineCompletionTriggerKind.Invoke */
  invokeKind: number;
}

export function createInlineProvider<Item>(deps: InlineDeps<Item>): {
  provideInlineCompletionItems(
    document: Pick<vscode.TextDocument, 'uri' | 'languageId' | 'getText' | 'offsetAt'>,
    position: vscode.Position,
    context: Pick<vscode.InlineCompletionContext, 'triggerKind'>,
    token: Pick<vscode.CancellationToken, 'isCancellationRequested' | 'onCancellationRequested'>,
  ): Promise<Item[] | undefined>;
} {
  return {
    async provideInlineCompletionItems(document, position, context, token) {
      if (deps.modelId() === '') return undefined;
      if (SKIPPED_SCHEMES.has(document.uri.scheme)) return undefined;
      if (!isLanguageEnabled(deps.enable(), document.languageId)) return undefined;
      if (token.isCancellationRequested) return undefined;
      const ctrl = new AbortController();
      const sub = token.onCancellationRequested(() => ctrl.abort());
      try {
        const text = await deps.engine.complete(
          {
            text: document.getText(),
            offset: document.offsetAt(position),
            path: deps.relativePath(document.uri),
            languageId: document.languageId,
            explicit: context.triggerKind === deps.invokeKind,
          },
          ctrl.signal,
        );
        return text ? [deps.makeItem(text, position)] : undefined;
      } finally {
        sub.dispose();
      }
    },
  };
}
