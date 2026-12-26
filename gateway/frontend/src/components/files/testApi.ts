// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Shared fixtures of the file panel tests.

import { vi } from 'vitest';
import type { FileNode, FileRoot } from '../../api';
import type { FilePanelApi } from './FilePanel';

export function node(path: string, type: 'file' | 'dir', extra: Partial<FileNode> = {}): FileNode {
  return {
    path,
    type,
    size: type === 'dir' ? 0 : 12,
    mtime: '2026-12-24T10:00:00Z',
    exec: false,
    version: type === 'dir' ? '' : 'v1',
    ...extra,
  };
}

export const ROOTS: FileRoot[] = [
  { path: '/me', writable: true, scope: 'user' },
  { path: '/chat', writable: true, scope: 'chat' },
];

export function makeFilesApi(overrides: Partial<FilePanelApi> = {}): FilePanelApi {
  const tree: Record<string, FileNode[]> = {
    '/me': [node('/me/docs', 'dir'), node('/me/a.md', 'file')],
    '/me/docs': [node('/me/docs/b.txt', 'file')],
    '/chat': [],
  };
  return {
    listRoots: vi.fn(async () => ROOTS),
    listFiles: vi.fn(async (path: string) => tree[path] ?? []),
    statFile: vi.fn(async (path: string) => node(path, 'file', { version: 'v9' })),
    readText: vi.fn(async () => ({ text: 'hello', version: 'v1' })),
    readBlob: vi.fn(async () => new Blob(['x'], { type: 'image/png' })),
    uploadFile: vi.fn(async (path: string) => ({ node: node(path, 'file'), conflict_path: '' })),
    makeDir: vi.fn(async (path: string) => node(path, 'dir')),
    moveFile: vi.fn(async (_from: string, to: string) => node(to, 'file')),
    deleteFile: vi.fn(async () => undefined),
    fileContentUrl: vi.fn((path: string) => `/api/portal/files/content?path=${path}`),
    listSnapshots: vi.fn(async () => []),
    listVersions: vi.fn(async () => []),
    restoreFiles: vi.fn(async () => ({ restored: 1, deleted: 0, conflict_paths: [] })),
    ...overrides,
  };
}
