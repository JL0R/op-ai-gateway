// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Cleans a model answer into the text to insert. Pure module: no `vscode` import.
import type { CompletionContext } from './context';

const OPEN_FENCE = /^\s*```[^\n]*\n/;
const CLOSE_FENCE = /\n[ \t]*```\s*$/;

/** The text to insert, or undefined when nothing useful is left. */
export function cleanCompletion(raw: string, ctx: CompletionContext): string | undefined {
  let text = raw;
  if (OPEN_FENCE.test(text)) {
    text = text.replace(OPEN_FENCE, '');
    text = text.replace(CLOSE_FENCE, '').replace(/^[ \t]*```\s*$/, '');
  }
  text = text.trimEnd();
  if (!ctx.multiline) {
    const nl = text.indexOf('\n');
    if (nl >= 0) text = text.slice(0, nl).trimEnd();
  }
  const lastLine = ctx.prefix.slice(ctx.prefix.lastIndexOf('\n') + 1);
  if (lastLine.trim() !== '' && text.trim() === lastLine.trim()) return undefined;
  // The longest tail that the document already has right after the cursor.
  for (let k = Math.min(text.length, ctx.suffix.length); k > 0; k--) {
    if (text.endsWith(ctx.suffix.slice(0, k))) {
      text = text.slice(0, text.length - k).trimEnd();
      break;
    }
  }
  return text.trim() === '' ? undefined : text;
}
