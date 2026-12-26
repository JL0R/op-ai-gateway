// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The shared file-project routes (/api/portal/file-projects). Mirrors
// portal.FileProjectDTO and friends; these are NOT the usage projects of
// ./projects.ts. Roles are owner, writer and reader.

import { type Fetcher, request, requestNoContent } from './transport';

export type FileProjectRole = 'owner' | 'writer' | 'reader';

export interface FileProjectMember {
  user_id: string;
  name: string;
  role: FileProjectRole;
  joined_at: string;
}

// role is the caller's own; storage_server_id is the owner's placement choice and
// comes to the owner only ('' / absent: the default server).
export interface FileProject {
  id: string;
  name: string;
  role: FileProjectRole;
  storage_server_id?: string;
  members: FileProjectMember[];
}

// A user the owner may add directly: a name only, never an e-mail address.
export interface FileProjectCandidate {
  id: string;
  name: string;
}

export interface FileProjectStorageServer {
  id: string;
  name: string;
}

export interface FileProjectInvite {
  id: string;
  email: string;
  role: FileProjectRole;
  expires_at: string;
}

// One existing area of a project as a member sees it. quota_bytes 0 is unlimited; chat_id is
// set for the area of one chat.
export interface FileProjectArea {
  root: string;
  scope: string;
  chat_id?: string;
  used_bytes: number;
  quota_bytes: number;
}

const BASE = '/api/portal/file-projects';

function projectPath(id: string): string {
  return `${BASE}/${encodeURIComponent(id)}`;
}

export function fileProjectsApi(fetcher: Fetcher) {
  return {
    listFileProjects: () => request<{ data: FileProject[] }>(fetcher, BASE).then((r) => r.data),
    // 400 file_projects.name_invalid, 409 file_projects.name_taken.
    createFileProject: (name: string) =>
      request<FileProject>(fetcher, BASE, { method: 'POST', body: { name } }),
    getFileProject: (id: string) => request<FileProject>(fetcher, projectPath(id)),
    renameFileProject: (id: string, name: string) =>
      request<FileProject>(fetcher, projectPath(id), { method: 'PATCH', body: { name } }),
    // '' clears the placement (the default server); it applies to areas created afterwards.
    setFileProjectStorageServer: (id: string, storageServerId: string) =>
      request<FileProject>(fetcher, projectPath(id), {
        method: 'PATCH',
        body: { storage_server_id: storageServerId },
      }),
    deleteFileProject: (id: string) =>
      requestNoContent(fetcher, projectPath(id), { method: 'DELETE' }),
    // Owner only: the servers the project may be placed on.
    fileProjectStorageServers: (id: string) =>
      request<{ data: FileProjectStorageServer[] }>(
        fetcher,
        `${projectPath(id)}/storage-servers`,
      ).then((r) => r.data),
    // Owner only: the users from shared groups and projects, by name; q filters by name.
    fileProjectCandidates: (id: string, q = '') => {
      const query = q ? `?q=${encodeURIComponent(q)}` : '';
      return request<{ data: FileProjectCandidate[] }>(
        fetcher,
        `${projectPath(id)}/candidates${query}`,
      ).then((r) => r.data);
    },
    fileProjectAreas: (id: string) =>
      request<{ data: FileProjectArea[] }>(fetcher, `${projectPath(id)}/areas`).then((r) => r.data),
    addFileProjectMember: (id: string, userId: string, role: FileProjectRole) =>
      request<FileProject>(fetcher, `${projectPath(id)}/members`, {
        method: 'POST',
        body: { user_id: userId, role },
      }),
    setFileProjectMemberRole: (id: string, userId: string, role: FileProjectRole) =>
      request<FileProject>(fetcher, `${projectPath(id)}/members/${encodeURIComponent(userId)}`, {
        method: 'PATCH',
        body: { role },
      }),
    // Removes a member; for the caller's own id it is leaving the project.
    removeFileProjectMember: (id: string, userId: string) =>
      requestNoContent(fetcher, `${projectPath(id)}/members/${encodeURIComponent(userId)}`, {
        method: 'DELETE',
      }),
    listFileProjectInvites: (id: string) =>
      request<{ data: FileProjectInvite[] }>(fetcher, `${projectPath(id)}/invites`).then(
        (r) => r.data,
      ),
    // 202 for every well-formed address, a user's or not: the answer never says which.
    inviteToFileProject: (id: string, email: string, role: FileProjectRole) =>
      request<FileProjectInvite>(fetcher, `${projectPath(id)}/invites`, {
        method: 'POST',
        body: { email, role },
      }),
    revokeFileProjectInvite: (id: string, inviteId: string) =>
      requestNoContent(fetcher, `${projectPath(id)}/invites/${encodeURIComponent(inviteId)}`, {
        method: 'DELETE',
      }),
    acceptFileProjectInvite: (token: string) =>
      request<FileProject>(fetcher, '/api/portal/file-project-invites/accept', {
        method: 'POST',
        body: { token },
      }),
  };
}
