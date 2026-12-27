// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The file-area routes: the files module probe, the caller's own areas and the
// admin list with quota editing. Mirrors the DTOs in portal (MyAreaDTO,
// AdminFileAreaDTO); open enums are typed as string on purpose.

import {
  buildQueryString,
  type Fetcher,
  request,
  requestBinary,
  requestNoContent,
  requestRawBody,
  requestText,
} from './transport';

// One of the caller's live file areas. quota_bytes 0 is unlimited.
export interface MyArea {
  id: string;
  root: string;
  scope: string;
  scope_ref: string;
  used_bytes: number;
  quota_bytes: number;
}

// One area as the admin list shows it: owners, servers and sizes only. It carries
// no group or chat title and no file name. quota_bytes 0 is unlimited.
export interface AdminFileArea {
  id: string;
  owner_kind: string;
  owner_id: string;
  owner_name: string;
  scope: string;
  storage_server_id: string;
  storage_server_name: string;
  used_bytes: number;
  quota_bytes: number;
  usage_at?: string;
  deleted_at?: string;
  // The volume's name, only on a workload volume area (owner_kind "workload").
  scope_ref?: string;
}

// One snapshot mark of a workload volume area, newest first in the list. The
// label is never part of it: only an area's owner reads one. state: "clean"
// (a stop), "paused" (an interval snapshot with the container paused) or
// "torn" (the container kept writing while it was copied).
export interface AdminAreaMark {
  seq: number;
  time: string;
  kind: string;
  state: string;
}

// The answer of a volume restore. restored is false when nothing ran: the
// state is marked torn and the request did not accept it (warning
// "may_be_torn"; suggested_seq is the newest clean or paused mark before it).
// A restore into a new volume answers the new area's id and name.
export interface AdminAreaRestoreResult {
  restored: boolean;
  warning?: string;
  suggested_seq?: number;
  area_id?: string;
  into?: string;
  files: number;
  deleted: number;
  // The journal seq the restore used: the newest mark at or before the request.
  seq?: number;
  // The area was restored but the restored mark could not be put: a working
  // copy a server kept from before the restore is not recognised.
  mark_failed?: boolean;
}

// One visible root of a chat's file panel (/me, /chat, ...). writable is false
// for a root the caller may only read.
export interface FileRoot {
  path: string;
  writable: boolean;
  scope: string;
  // The journal seq of the root's area (0 without an area yet); it moves with
  // every change. Absent while the gateway holds no current tree of it.
  seq?: number;
}

// One file or folder as the panel routes answer it. version is the content
// version a save names as its base; folders carry an empty one.
export interface FileNode {
  path: string;
  type: string;
  size: number;
  mtime: string;
  exec: boolean;
  version: string;
}

export interface FileSnapshot {
  seq: number;
  time: string;
}

export interface FileVersion {
  version: string;
  seq: number;
  time: string;
  size: number;
  writer: string;
  deleted: boolean;
}

// A save: conflict_path is the conflict copy of the writer's content when the
// base version was stale ('' on a clean save).
export interface FileSaveResult {
  node: FileNode;
  conflict_path: string;
}

export interface FileRestoreResult {
  restored: number;
  deleted: number;
  conflict_paths: string[];
}

// chatId scopes the chat-bound roots (/chat, /project/<name>/chat); it is left
// out for a path of an account-wide root.
type ChatScope = { chatId?: string };

const FILES = '/api/portal/files';

function scoped(chatId: string | undefined) {
  return chatId ? { chat_id: chatId } : {};
}

export function filesApi(fetcher: Fetcher) {
  return {
    // The EFFECTIVE files switch (the sub-switch AND storage); readable by every
    // gateway:use caller even while the module is off.
    getFilesEnabled: () =>
      request<{ files_enabled: boolean }>(fetcher, '/api/portal/files/enabled'),
    listMyAreas: () => request<{ data: MyArea[] }>(fetcher, '/api/portal/files/areas'),
    // Admin scope, not gated on the module: soft-deleted areas are included.
    listAdminAreas: () => request<{ data: AdminFileArea[] }>(fetcher, '/api/admin/files/areas'),
    // 0 is unlimited; a negative value is 400 files.quota_invalid.
    setAdminAreaQuota: (id: string, quotaBytes: number) =>
      requestNoContent(fetcher, `/api/admin/files/areas/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        body: { quota_bytes: quotaBytes },
      }),

    // Workload volume areas only (admin scope); any other area is 404 files.not_found.
    listAdminAreaSnapshots: (id: string) =>
      request<{ data: AdminAreaMark[] }>(
        fetcher,
        `/api/admin/files/areas/${encodeURIComponent(id)}/snapshots`,
      ),
    // into "" restores the area itself (409 files.leased while a holder holds its
    // lease or the container runs); a volume name restores into a new volume area.
    restoreAdminArea: (id: string, body: { seq: number; into: string; accept_torn: boolean }) =>
      request<AdminAreaRestoreResult>(
        fetcher,
        `/api/admin/files/areas/${encodeURIComponent(id)}/restore`,
        { method: 'POST', body },
      ),
    // Ends the area's lease; the old holder's late writes are refused.
    breakAdminAreaLease: (id: string) =>
      request<{ epoch: number }>(
        fetcher,
        `/api/admin/files/areas/${encodeURIComponent(id)}/break-lease`,
        { method: 'POST' },
      ),

    // The panel routes below run as the caller; every path is root-prefixed.
    listRoots: (chatId?: string) =>
      request<{ data: FileRoot[] }>(
        fetcher,
        `${FILES}/roots${buildQueryString(scoped(chatId))}`,
      ).then((r) => r.data),
    listFiles: (path: string, opts: ChatScope & { depth?: number } = {}) =>
      request<{ data: FileNode[] }>(
        fetcher,
        `${FILES}/list${buildQueryString({ path, depth: opts.depth, ...scoped(opts.chatId) })}`,
      ).then((r) => r.data),
    statFile: (path: string, opts: ChatScope = {}) =>
      request<FileNode>(
        fetcher,
        `${FILES}/stat${buildQueryString({ path, ...scoped(opts.chatId) })}`,
      ),
    // A URL for a link or an image src; the session cookie authenticates it.
    fileContentUrl: (path: string, opts: ChatScope & { seq?: number; inline?: boolean } = {}) =>
      `${FILES}/content${buildQueryString({
        path,
        seq: opts.seq,
        inline: opts.inline ? '1' : undefined,
        ...scoped(opts.chatId),
      })}`,
    // The text of a file and the version it was read at (the base of a save). The
    // version is read first: a change in between turns the save into a conflict
    // copy rather than a lost write.
    readText: async (path: string, opts: ChatScope = {}) => {
      const node = await request<FileNode>(
        fetcher,
        `${FILES}/stat${buildQueryString({ path, ...scoped(opts.chatId) })}`,
      );
      const text = await requestText(
        fetcher,
        `${FILES}/content${buildQueryString({ path, ...scoped(opts.chatId) })}`,
      );
      return { text, version: node.version };
    },
    // baseVersion '' creates: an existing path then answers 409 files.exists.
    uploadFile: (
      path: string,
      body: Blob,
      opts: ChatScope & { baseVersion?: string; signal?: AbortSignal } = {},
    ) =>
      requestRawBody<FileSaveResult>(
        fetcher,
        `${FILES}/content${buildQueryString({
          path,
          base_version: opts.baseVersion,
          ...scoped(opts.chatId),
        })}`,
        {
          method: 'PUT',
          body,
          ...(opts.signal ? { signal: opts.signal } : {}),
        },
      ),
    // The bytes of a file (an image to attach); a failure is the PortalApiError.
    readBlob: (path: string, opts: ChatScope = {}) =>
      requestBinary(
        fetcher,
        `${FILES}/content${buildQueryString({ path, ...scoped(opts.chatId) })}`,
      ),
    makeDir: (path: string, opts: ChatScope = {}) =>
      request<FileNode>(fetcher, `${FILES}/mkdir`, {
        method: 'POST',
        body: { path, ...scoped(opts.chatId) },
      }),
    moveFile: (from: string, to: string, opts: ChatScope = {}) =>
      request<FileNode>(fetcher, `${FILES}/move`, {
        method: 'POST',
        body: { from, to, ...scoped(opts.chatId) },
      }),
    deleteFile: (path: string, opts: ChatScope & { baseVersion?: string } = {}) =>
      requestNoContent(fetcher, `${FILES}/delete`, {
        method: 'POST',
        body: {
          path,
          ...(opts.baseVersion ? { base_version: opts.baseVersion } : {}),
          ...scoped(opts.chatId),
        },
      }),
    // The points in time of a root's history, for the folder restore picker.
    listSnapshots: (root: string, opts: ChatScope = {}) =>
      request<{ data: FileSnapshot[] }>(
        fetcher,
        `${FILES}/snapshots${buildQueryString({ root, ...scoped(opts.chatId) })}`,
      ).then((r) => r.data),
    listVersions: (path: string, opts: ChatScope = {}) =>
      request<{ data: FileVersion[] }>(
        fetcher,
        `${FILES}/versions${buildQueryString({ path, ...scoped(opts.chatId) })}`,
      ).then((r) => r.data),
    // Restores a file or folder to its state at seq; to '' restores in place,
    // else the restored tree lands under that path of the same root.
    restoreFiles: (args: { path: string; seq: number; to?: string; chatId?: string }) =>
      request<FileRestoreResult>(fetcher, `${FILES}/restore`, {
        method: 'POST',
        body: {
          path: args.path,
          seq: args.seq,
          ...(args.to ? { to: args.to } : {}),
          ...scoped(args.chatId),
        },
      }),
  };
}
