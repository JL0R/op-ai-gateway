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
 * The last `max` characters of the prefix, starting at a line start. The
 * cursor's own line is never cut: when no line start lies in the window, the
 * whole own line stays.
 */
function trimPrefix(prefix: string, max: number): string {
  if (prefix.length <= max) return prefix;
  const cut = prefix.length - Math.max(0, max);
  if (cut > 0 && prefix[cut - 1] === '\n') return prefix.slice(cut);
  const nl = prefix.indexOf('\n', cut);
  if (nl >= 0) return prefix.slice(nl + 1);
  return prefix.slice(prefix.lastIndexOf('\n') + 1);
}

/**
 * The first `max` characters of the suffix, ending at a line end. The rest of
 * the cursor's own line is never cut.
 */
function trimSuffix(suffix: string, max: number): string {
  if (suffix.length <= max) return suffix;
  const nl = suffix.lastIndexOf('\n', Math.max(0, max));
  if (nl >= 0) return suffix.slice(0, nl);
  const first = suffix.indexOf('\n');
  return first < 0 ? suffix : suffix.slice(0, first);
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
