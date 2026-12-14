// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The text around the cursor that goes into a completion request. Pure
// module: no `vscode` import.

export interface CompletionContext {
  prefix: string;
  suffix: string;
  /** The cursor is on a blank line (or in its indentation): more than one line may follow. */
  multiline: boolean;
}

export interface ContextLimits {
  maxPrefixChars: number;
  maxSuffixChars: number;
  /** Total budget for prefix + suffix; the prefix shrinks first, then the suffix. */
  maxPromptChars?: number;
}

/**
 * The last `max` characters of the prefix, starting at a line start. When no
 * line start lies in the window, the cursor's own line is capped by characters.
 */
function trimPrefix(prefix: string, max: number): string {
  if (prefix.length <= max) return prefix;
  const cut = prefix.length - Math.max(0, max);
  if (cut > 0 && prefix[cut - 1] === '\n') return prefix.slice(cut);
  const nl = prefix.indexOf('\n', cut);
  if (nl >= 0) return prefix.slice(nl + 1);
  // Only the cursor's own line is left: keep the characters nearest the cursor.
  const own = prefix.slice(prefix.lastIndexOf('\n') + 1);
  return own.slice(own.length - Math.max(0, Math.min(own.length, max)));
}

/**
 * The first `max` characters of the suffix, ending at a line end; the rest of
 * the cursor's own line is capped by characters when it alone exceeds `max`.
 */
function trimSuffix(suffix: string, max: number): string {
  if (suffix.length <= max) return suffix;
  const nl = suffix.lastIndexOf('\n', Math.max(0, max));
  // No line end in the window: cap the rest of the cursor's line by characters.
  const head = nl >= 0 ? suffix.slice(0, nl) : suffix.slice(0, Math.max(0, max));
  return head.endsWith('\r') ? head.slice(0, -1) : head;
}

export function extractContext(
  text: string,
  offset: number,
  limits: ContextLimits,
): CompletionContext {
  const before = text.slice(0, offset);
  const lineFragment = before.slice(before.lastIndexOf('\n') + 1);
  let prefix = trimPrefix(before, limits.maxPrefixChars);
  let suffix = trimSuffix(text.slice(offset), limits.maxSuffixChars);
  const budget = limits.maxPromptChars;
  if (budget !== undefined && prefix.length + suffix.length > budget) {
    prefix = trimPrefix(prefix, budget - suffix.length);
    if (prefix.length + suffix.length > budget) {
      suffix = trimSuffix(suffix, budget - prefix.length);
    }
  }
  return { prefix, suffix, multiline: lineFragment.trim() === '' };
}
