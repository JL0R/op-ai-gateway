// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { FileProjectView } from './FileProjectView';
import { ToastProvider } from '../shared/ToastProvider';
import { formatBytes } from '../shared/formatBytes';
import { PortalApiError } from '../../api/transport';
import { messages, type Locale } from '../../i18n';
import type { ChatSummary, FileProject, FileProjectInvite } from '../../api';

const OWNER_ID = 'usr_owner';

function makeProject(overrides: Partial<FileProject> = {}): FileProject {
  return {
    id: 'fp_1',
    name: 'Apollo',
    role: 'owner',
    storage_server_id: '',
    members: [
      { user_id: OWNER_ID, name: 'Olivia Owner', role: 'owner', joined_at: '2026-12-01T10:00:00Z' },
    ],
    ...overrides,
  };
}

function makeApi(opts: { project?: FileProject; chats?: ChatSummary[] } = {}) {
  let project = opts.project ?? makeProject();
  let invites: FileProjectInvite[] = [];
  const api = {
    listFileProjects: vi.fn(async () => [project]),
    createFileProject: vi.fn(async (name: string) => makeProject({ name })),
    acceptFileProjectInvite: vi.fn(async (_token: string) => project),
    getFileProject: vi.fn(async (_id: string) => project),
    renameFileProject: vi.fn(async (_id: string, _name: string) => project),
    deleteFileProject: vi.fn(async (_id: string) => undefined),
    setFileProjectStorageServer: vi.fn(async (_id: string, _server: string) => project),
    fileProjectStorageServers: vi.fn(async () => [{ id: 'srv_1', name: 'Storage One' }]),
    fileProjectCandidates: vi.fn(async (_id: string, _q?: string) => [
      { id: 'usr_ben', name: 'Ben Candidate' },
    ]),
    addFileProjectMember: vi.fn(async (_id: string, userId: string, role: string) => {
      project = {
        ...project,
        members: [
          ...project.members,
          {
            user_id: userId,
            name: 'Ben Candidate',
            role: role as FileProject['role'],
            joined_at: '2026-12-02T10:00:00Z',
          },
        ],
      };
      return project;
    }),
    setFileProjectMemberRole: vi.fn(async () => project),
    removeFileProjectMember: vi.fn(async (_id: string, _userId: string) => undefined),
    listFileProjectInvites: vi.fn(async (_id: string) => invites),
    inviteToFileProject: vi.fn(async (_id: string, email: string, role: string) => {
      const invite = {
        id: `inv_${invites.length + 1}`,
        email,
        role: role as FileProject['role'],
        expires_at: '2026-12-08T10:00:00Z',
      };
      invites = [...invites, invite];
      return invite;
    }),
    revokeFileProjectInvite: vi.fn(async (_id: string, _inviteId: string) => undefined),
    listChatGroups: vi.fn(async (_projectId?: string) => ({ data: [] })),
    createChatGroup: vi.fn(),
    renameChatGroup: vi.fn(),
    deleteChatGroup: vi.fn(),
    setChatGroupChats: vi.fn(),
    fileProjectAreas: vi.fn(async (_id: string) => [
      { root: '/project/Apollo', scope: 'all', used_bytes: 2048, quota_bytes: 10240 },
      { root: '/project/Apollo/chat', scope: 'chat', chat_id: 'c1', used_bytes: 0, quota_bytes: 0 },
    ]),
    chats: vi.fn(async () => ({ data: opts.chats ?? [] })),
  };
  return api;
}

for (const locale of ['de', 'en'] as readonly Locale[]) {
  const t = messages[locale];

  function renderView(
    api: ReturnType<typeof makeApi>,
    props: { inviteToken?: string | null; onOpenChat?: (id: string) => void } = {},
  ) {
    const onInviteHandled = vi.fn();
    const onChanged = vi.fn();
    render(
      <ToastProvider>
        <FileProjectView
          t={t}
          api={api}
          userId={OWNER_ID}
          inviteToken={props.inviteToken ?? null}
          onInviteHandled={onInviteHandled}
          onChanged={onChanged}
          onOpenChat={props.onOpenChat ?? vi.fn()}
        />
      </ToastProvider>,
    );
    return { onInviteHandled, onChanged };
  }

  async function openProject(name = 'Apollo') {
    fireEvent.click(
      await screen.findByRole('button', { name: `${t.fileProjectChatOpen} ${name}` }),
    );
  }

  afterEach(cleanup);

  describe(`FileProjectView [${locale}]`, () => {
    it('adds a member from the candidate picker and shows the role', async () => {
      const api = makeApi();
      renderView(api);
      await openProject();
      const combo = await screen.findByRole('combobox', { name: t.fileProjectCandidateLabel });
      fireEvent.mouseDown(combo);
      fireEvent.click(await screen.findByRole('option', { name: 'Ben Candidate' }));
      fireEvent.click(screen.getByRole('button', { name: t.fileProjectAddMember }));
      await waitFor(() =>
        expect(api.addFileProjectMember).toHaveBeenCalledWith('fp_1', 'usr_ben', 'writer'),
      );
      const row = (await screen.findByText('Ben Candidate', { selector: 'td' })).closest('tr')!;
      expect(within(row).getByText(t.fileProjectRoleWriter)).toBeInTheDocument();
      // The owner's own row shows the owner role as text, not as a control.
      const ownRow = screen.getByText('Olivia Owner').closest('tr')!;
      expect(within(ownRow).getByText(t.fileProjectRoleOwner)).toBeInTheDocument();
      // The owner's server choices are asked for this project.
      expect(api.fileProjectStorageServers).toHaveBeenCalledWith('fp_1');
    });

    it('shows the same confirmation after any email invite', async () => {
      const api = makeApi();
      renderView(api);
      await openProject();
      const field = await screen.findByLabelText(t.fileProjectInviteEmailLabel);
      const send = screen.getByRole('button', { name: t.fileProjectInviteSend });
      for (const email of ['known@example.org', 'nobody@example.net']) {
        fireEvent.change(field, { target: { value: email } });
        fireEvent.click(send);
        await waitFor(() =>
          expect(api.inviteToFileProject).toHaveBeenLastCalledWith('fp_1', email, 'writer'),
        );
        expect((await screen.findByText(t.fileProjectInviteSent)).textContent).toBe(
          t.fileProjectInviteSent,
        );
      }
      if (locale === 'en') {
        expect(t.fileProjectInviteSent).toBe(
          'If this address belongs to a portal user, they will get an invitation.',
        );
      }
      // Both invites are listed with a revoke control.
      expect(screen.getByText('known@example.org')).toBeInTheDocument();
      fireEvent.click(
        screen.getByRole('button', { name: `${t.fileProjectInviteRevoke} nobody@example.net` }),
      );
      await waitFor(() =>
        expect(api.revokeFileProjectInvite).toHaveBeenCalledWith('fp_1', 'inv_2'),
      );
    });

    it('accepts an invite from the link', async () => {
      const api = makeApi();
      const { onInviteHandled, onChanged } = renderView(api, { inviteToken: 'ab'.repeat(32) });
      await waitFor(() =>
        expect(api.acceptFileProjectInvite).toHaveBeenCalledWith('ab'.repeat(32)),
      );
      expect(api.acceptFileProjectInvite).toHaveBeenCalledTimes(1);
      // The project the invite was for opens.
      await waitFor(() => expect(api.getFileProject).toHaveBeenCalledWith('fp_1'));
      expect(await screen.findByRole('heading', { name: 'Apollo' })).toBeInTheDocument();
      expect(onInviteHandled).toHaveBeenCalled();
      expect(onChanged).toHaveBeenCalled();
    });

    it('reports a refused invite and still hands the token back', async () => {
      const api = makeApi();
      api.acceptFileProjectInvite.mockRejectedValueOnce(
        new PortalApiError(404, 'file_projects.invite_not_found', 'gone'),
      );
      const { onInviteHandled } = renderView(api, { inviteToken: 'cd'.repeat(32) });
      expect(
        await screen.findByText(new RegExp(t.errorFileProjectsInviteNotFound)),
      ).toBeInTheDocument();
      expect(onInviteHandled).toHaveBeenCalled();
    });

    it('leaving as owner warns that ownership passes on', async () => {
      const api = makeApi();
      renderView(api);
      await openProject();
      fireEvent.click(await screen.findByRole('button', { name: t.fileProjectLeave }));
      const dialog = await screen.findByRole('dialog');
      expect(
        within(dialog).getByText(new RegExp(t.fileProjectLeaveOwnerBody.slice(0, 40))),
      ).toBeInTheDocument();
      fireEvent.click(within(dialog).getByRole('button', { name: t.fileProjectLeave }));
      await waitFor(() =>
        expect(api.removeFileProjectMember).toHaveBeenCalledWith('fp_1', OWNER_ID),
      );
    });

    it('does not offer the owner controls to a reader and lists the shared chats', async () => {
      const api = makeApi({
        project: makeProject({
          role: 'reader',
          members: [
            {
              user_id: OWNER_ID,
              name: 'Rita Reader',
              role: 'reader',
              joined_at: '2026-12-01T10:00:00Z',
            },
          ],
        }),
        chats: [
          {
            id: 'c1',
            title: 'Launch plan',
            created_at: '',
            updated_at: '',
            project_id: 'fp_1',
            shared: true,
            can_write: false,
            creator_name: 'Wanda Writer',
          },
        ],
      });
      const onOpenChat = vi.fn();
      renderView(api, { onOpenChat });
      await openProject();
      expect(await screen.findByText('Launch plan')).toBeInTheDocument();
      expect(screen.queryByRole('button', { name: t.fileProjectAddMember })).toBeNull();
      expect(screen.queryByRole('button', { name: t.fileProjectDelete })).toBeNull();
      expect(api.fileProjectCandidates).not.toHaveBeenCalled();
      fireEvent.click(screen.getByRole('button', { name: `${t.fileProjectChatOpen} Launch plan` }));
      expect(onOpenChat).toHaveBeenCalledWith('c1');
      // The areas list each root with its usage and quota (0 = no quota).
      const root = screen.getByText('/project/Apollo').closest('tr')!;
      expect(
        within(root).getByText(t.fileProjectAreaUsage(formatBytes(2048), formatBytes(10240))),
      ).toBeInTheDocument();
      const chatArea = screen.getByText('/project/Apollo/chat').closest('tr')!;
      expect(
        within(chatArea).getByText(t.fileProjectAreaUnlimited(formatBytes(0))),
      ).toBeInTheDocument();
      expect(within(chatArea).getByText(t.fileProjectAreaChat('Launch plan'))).toBeInTheDocument();
    });
  });
}
