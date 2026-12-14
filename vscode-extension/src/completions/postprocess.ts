// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Cleans a model answer into the text to insert. Pure module: no `vscode` import.
import type { CompletionContext } from './context';

const OPEN_FENCE = /^\s*```[^\n]*\n/;
const CLOSE_FENCE = /\n[ \t]*```\s*$/;

/** The last prefix line that has text, '' when there is none. */
function lastTextLine(prefix: string): string {
  const lines = prefix.split('\n');
  for (let i = lines.length - 1; i >= 0; i--) {
    if (lines[i]!.trim() !== '') return lines[i]!;
  }
  return '';
}

/**
 * Cuts the tail of `text` that the document already has after the cursor: the
 * whole rest of the cursor line, or (multiline) a run of whole following lines.
 */
function cutDuplicatedTail(text: string, suffix: string, multiline: boolean): string {
  const lines = suffix.split('\n').map((l) => (l.endsWith('\r') ? l.slice(0, -1) : l));
  const rest = lines[0]!;
  if (rest.trim() !== '')
    return text.endsWith(rest) ? text.slice(0, text.length - rest.length) : text;
  if (!multiline) return text;
  const following = lines.slice(1);
  for (let j = following.length; j > 0; j--) {
    const run = following.slice(0, j).join('\n');
    if (run.trim() === '') continue;
    if (text === run) return '';
    if (text.endsWith(`\n${run}`)) return text.slice(0, text.length - run.length - 1);
  }
  return text;
}

const BOUNDARY = /[\s\p{P}\p{S}]/u;

/**
 * Chat models restate the code before the cursor. Drops the longest tail S of
 * the cursor line's prefix (indentation stripped) that the completion starts
 * with, when S begins at a token boundary. The completion's own leading
 * whitespace is ignored for the match and dropped with S.
 */
function dropRestatedLineStart(text: string, prefix: string): string {
  const line = prefix.slice(prefix.lastIndexOf('\n') + 1).trimStart();
  const body = text.trimStart();
  for (let i = 0; i < line.length; i++) {
    if (i > 0 && !BOUNDARY.test(line[i - 1]!)) continue;
    const s = line.slice(i);
    if (s.trim() !== '' && body.startsWith(s)) return body.slice(s.length);
  }
  return text;
}

export interface CleanOptions {
  /** The answer came from a chat model, which may restate the start of the cursor line. */
  chat?: boolean;
}

/** The text to insert, or undefined when nothing useful is left. */
export function cleanCompletion(
  raw: string,
  ctx: CompletionContext,
  opts: CleanOptions = {},
): string | undefined {
  let text = raw;
  if (OPEN_FENCE.test(text)) {
    text = text.replace(OPEN_FENCE, '').replace(/^[ \t]*```\s*$/, '');
  }
  text = text.replace(CLOSE_FENCE, '').trimEnd();
  if (opts.chat) text = dropRestatedLineStart(text, ctx.prefix);
  if (!ctx.multiline) {
    const nl = text.indexOf('\n');
    if (nl >= 0) text = text.slice(0, nl).trimEnd();
  }
  const lastLine = lastTextLine(ctx.prefix);
  if (lastLine !== '' && text.trim() === lastLine.trim()) return undefined;
  text = cutDuplicatedTail(text, ctx.suffix, ctx.multiline).trimEnd();
  return text.trim() === '' ? undefined : text;
}
