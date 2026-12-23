// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Path and attachment helpers of the chat file panel. Paths are the root-prefixed
// paths the portal routes use (/me/docs/a.md); they are never parsed beyond
// splitting at '/'.

import { formatBytes } from '../shared/formatBytes';

// A file larger than this is not previewed or edited in the panel.
export const PREVIEW_MAX_BYTES = 1024 * 1024;
// A text file larger than this is not inlined into the composer.
export const ATTACH_TEXT_MAX_BYTES = 256 * 1024;

const IMAGE_MIME: Record<string, string> = {
  png: 'image/png',
  jpg: 'image/jpeg',
  jpeg: 'image/jpeg',
  gif: 'image/gif',
  webp: 'image/webp',
};

export function baseName(path: string): string {
  return path.slice(path.lastIndexOf('/') + 1);
}

export function parentPath(path: string): string {
  const i = path.lastIndexOf('/');
  return i <= 0 ? '/' : path.slice(0, i);
}

export function joinPath(dir: string, name: string): string {
  return dir.endsWith('/') ? `${dir}${name}` : `${dir}/${name}`;
}

// The scope argument of the api calls: the chat id only when there is one, so a
// call for an account-wide path carries no chat at all.
export function chatScope(chatId: string | null | undefined): { chatId?: string } {
  return chatId ? { chatId } : {};
}

// The image type of a file by its extension, '' for any other file.
export function imageMime(path: string): string {
  const dot = path.lastIndexOf('.');
  return dot < 0 ? '' : (IMAGE_MIME[path.slice(dot + 1).toLowerCase()] ?? '');
}

// A fence longer than any run of backticks in the text, so the text cannot end it.
function fenceFor(text: string): string {
  let longest = 0;
  for (const run of text.match(/`+/g) ?? []) longest = Math.max(longest, run.length);
  return '`'.repeat(Math.max(3, longest + 1));
}

// A text file as the composer takes it: a header naming path and version, then
// the content in a fenced block. These lines go to the model, so they are not
// localized.
export function textAttachment(path: string, version: string, text: string): string {
  const fence = fenceFor(text);
  const body = text.endsWith('\n') ? text : `${text}\n`;
  return `File ${path} (version ${version}):\n${fence}\n${body}${fence}`;
}

// What stands for a file that is not inlined (binary, too large, an image the
// model cannot see): the model reads it with the files tools.
export function noteAttachment(path: string, size: number): string {
  return `Attached file ${path} (${formatBytes(size)}); use the files tools to read it.`;
}
