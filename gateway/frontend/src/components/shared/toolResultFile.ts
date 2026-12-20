// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// File names and types for saving a tool result from the chat.

// The extension and media type a tool result's text is saved under: JSON when it is an object or
// an array (a structured result), plain text for everything else, including a bare JSON scalar.
export function toolResultFile(text: string): {
  extension: 'json' | 'txt';
  mime: 'application/json' | 'text/plain';
} {
  try {
    const parsed: unknown = JSON.parse(text);
    if (typeof parsed === 'object' && parsed !== null) {
      return { extension: 'json', mime: 'application/json' };
    }
  } catch {
    // not JSON: plain text
  }
  return { extension: 'txt', mime: 'text/plain' };
}

function safePart(value: string): string {
  return value.replace(/[^A-Za-z0-9._-]/g, '-');
}

// The download name of a tool result's text (`index` null) or of its image number `index + 1`.
export function toolDownloadName(
  serverSlug: string,
  tool: string,
  callId: string,
  index: number | null,
  extension: string,
): string {
  const position = index === null ? '' : `-${index + 1}`;
  return `tool-${safePart(serverSlug)}-${safePart(tool)}-${safePart(callId)}${position}.${extension}`;
}
