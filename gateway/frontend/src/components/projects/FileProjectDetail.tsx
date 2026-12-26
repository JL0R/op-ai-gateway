// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useState, type SubmitEvent } from 'react';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  FormControlLabel,
  Stack,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Typography,
} from '@mui/material';
import type {
  ChatGroup,
  ChatSummary,
  FileProject,
  FileProjectCandidate,
  FileProjectInvite,
  FileProjectRole,
  FileProjectStorageServer,
  FileProjectArea,
} from '../../api';
import type { PortalApi, Translation } from '../shared/types';
import { ConfirmDialog } from '../shared/ConfirmDialog';
import { Field } from '../shared/Field';
import { PageTitle } from '../shared/PageTitle';
import { Panel } from '../shared/Panel';
import { SearchableSelect } from '../shared/SearchableSelect';
import { SelectField } from '../shared/SelectField';
import { useToast } from '../shared/ToastProvider';
import { formatDate, formatPortalError } from '../shared/format';
import { formatBytes } from '../shared/formatBytes';

export type FileProjectDetailApi = Pick<
  PortalApi,
  | 'getFileProject'
  | 'renameFileProject'
  | 'deleteFileProject'
  | 'setFileProjectStorageServer'
  | 'fileProjectStorageServers'
  | 'fileProjectCandidates'
  | 'addFileProjectMember'
  | 'setFileProjectMemberRole'
  | 'removeFileProjectMember'
  | 'listFileProjectInvites'
  | 'inviteToFileProject'
  | 'revokeFileProjectInvite'
  | 'listChatGroups'
  | 'createChatGroup'
  | 'renameChatGroup'
  | 'deleteChatGroup'
  | 'setChatGroupChats'
  | 'fileProjectAreas'
  | 'chats'
>;

const ASSIGNABLE_ROLES: FileProjectRole[] = ['writer', 'reader'];
const ALL_ROLES: FileProjectRole[] = ['owner', 'writer', 'reader'];

function roleLabel(t: Translation, role: string): string {
  if (role === 'owner') return t.fileProjectRoleOwner;
  if (role === 'writer') return t.fileProjectRoleWriter;
  return t.fileProjectRoleReader;
}

// Who started a shared chat: the creator's name, a note for a creator who has left the
// project, or nothing (a personal chat).
function chatCreatorLabel(t: Translation, chat: ChatSummary): string {
  if (chat.creator_name) return t.fileProjectChatBy(chat.creator_name);
  if (chat.former_member) return t.fileProjectChatFormerMember;
  return '';
}

function RoleSelect({
  t,
  id,
  label,
  value,
  roles,
  onChange,
}: Readonly<{
  t: Translation;
  id: string;
  label: string;
  value: FileProjectRole;
  roles: FileProjectRole[];
  onChange: (role: FileProjectRole) => void;
}>) {
  return (
    <SelectField
      id={id}
      label={label}
      size="small"
      value={value}
      onChange={(event) => onChange(event.target.value as FileProjectRole)}
    >
      {roles.map((role) => (
        <option key={role} value={role}>
          {roleLabel(t, role)}
        </option>
      ))}
    </SelectField>
  );
}

/**
 * One file project: members and roles, invitations, storage server, groups, areas and the
 * shared chats. The owner manages all of it; writers and readers see it and can leave. Every
 * change reloads the project from the server, so the page never shows a role it guessed.
 */
export function FileProjectDetail({
  t,
  api,
  projectId,
  userId,
  onBack,
  onChanged,
  onOpenChat,
}: Readonly<{
  t: Translation;
  api: FileProjectDetailApi;
  projectId: string;
  userId: string;
  onBack: () => void;
  // The project, its members or its chats changed (or the caller left): the caller's lists
  // elsewhere (the chat sidebar) re-read.
  onChanged: () => void;
  onOpenChat: (chatId: string) => void;
}>) {
  const { showError, showSuccess } = useToast();
  const [project, setProject] = useState<FileProject | null>(null);
  const [invites, setInvites] = useState<FileProjectInvite[]>([]);
  const [servers, setServers] = useState<FileProjectStorageServer[]>([]);
  const [groups, setGroups] = useState<ChatGroup[]>([]);
  const [areas, setAreas] = useState<FileProjectArea[]>([]);
  const [chats, setChats] = useState<ChatSummary[]>([]);
  const [error, setError] = useState('');

  const [renameValue, setRenameValue] = useState('');
  const [storageValue, setStorageValue] = useState('');
  const [candidates, setCandidates] = useState<FileProjectCandidate[]>([]);
  const [candidateId, setCandidateId] = useState('');
  const [addRole, setAddRole] = useState<FileProjectRole>('writer');
  const [inviteEmail, setInviteEmail] = useState('');
  const [inviteRole, setInviteRole] = useState<FileProjectRole>('writer');
  // The one confirmation of an email invitation, shown identically after every 202.
  const [inviteNote, setInviteNote] = useState(false);
  const [groupName, setGroupName] = useState('');
  const [groupEdits, setGroupEdits] = useState<Record<string, string[]>>({});
  // The group being renamed in place, with the name typed so far.
  const [renaming, setRenaming] = useState<{ id: string; value: string } | null>(null);
  const [confirm, setConfirm] = useState<
    null | 'leave' | 'delete' | { member: string; name: string } | { group: ChatGroup }
  >(null);

  const owner = project?.role === 'owner';
  const writer = project !== null && project.role !== 'reader';

  const fail = useCallback((err: unknown) => showError(formatPortalError(err, t)), [showError, t]);

  // Everything the page shows, in one pass; the owner-only reads are skipped for others.
  const load = useCallback(async () => {
    try {
      const p = await api.getFileProject(projectId);
      setProject(p);
      setRenameValue(p.name);
      setStorageValue(p.storage_server_id ?? '');
      setError('');
      const isOwner = p.role === 'owner';
      const [inviteList, serverList, candidateList, groupList, areaList, chatList] =
        await Promise.all([
          isOwner ? api.listFileProjectInvites(projectId) : Promise.resolve([]),
          isOwner ? api.fileProjectStorageServers(projectId) : Promise.resolve([]),
          isOwner ? api.fileProjectCandidates(projectId) : Promise.resolve([]),
          api.listChatGroups(projectId).then((r) => r.data),
          api.fileProjectAreas(projectId),
          api.chats().then((r) => r.data),
        ]);
      setInvites(inviteList);
      setServers(serverList);
      setCandidates(candidateList);
      setGroups(groupList);
      setAreas(areaList);
      setChats(chatList.filter((chat) => chat.project_id === projectId));
      setGroupEdits({});
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  }, [api, projectId, t]);

  useEffect(() => {
    void load();
  }, [load]);

  // Runs one change, then re-reads the page and tells the caller's other lists.
  async function change(action: () => Promise<unknown>, message?: string) {
    try {
      await action();
      if (message) showSuccess(message);
      await load();
      onChanged();
    } catch (err) {
      fail(err);
    }
  }

  if (!project) {
    return (
      <>
        <Button type="button" onClick={onBack} sx={{ mb: 2 }}>
          {t.fileProjectsBack}
        </Button>
        {error ? <Alert severity="error">{error}</Alert> : <Typography>{t.loading}</Typography>}
      </>
    );
  }

  const sharedChats = chats.filter((chat) => chat.shared);
  const assignable = chats.filter((chat) => chat.can_write !== false);
  const members = project.members;
  const isSelfMember = members.some((m) => m.user_id === userId);

  function submitAddMember(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!candidateId) return;
    void change(async () => {
      await api.addFileProjectMember(projectId, candidateId, addRole);
      setCandidateId('');
    });
  }

  function submitInvite(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    const email = inviteEmail.trim();
    if (!email) return;
    void (async () => {
      try {
        await api.inviteToFileProject(projectId, email, inviteRole);
        setInviteNote(true);
        setInviteEmail('');
        setInvites(await api.listFileProjectInvites(projectId));
      } catch (err) {
        setInviteNote(false);
        fail(err);
      }
    })();
  }

  function submitCreateGroup(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    const name = groupName.trim();
    if (!name) return;
    void change(async () => {
      await api.createChatGroup(name, projectId);
      setGroupName('');
    });
  }

  function groupChatIds(group: ChatGroup): string[] {
    return groupEdits[group.id] ?? group.chat_ids;
  }

  function toggleGroupChat(group: ChatGroup, chatId: string, on: boolean) {
    const current = groupChatIds(group);
    const next = on ? [...current, chatId] : current.filter((id) => id !== chatId);
    setGroupEdits((prev) => ({ ...prev, [group.id]: next }));
  }

  function confirmTitle(): string {
    if (confirm === 'leave') return t.fileProjectLeaveTitle(project?.name ?? '');
    if (confirm === 'delete') return t.fileProjectDeleteTitle(project?.name ?? '');
    if (confirm && 'member' in confirm) return t.fileProjectRemoveTitle(confirm.name);
    if (confirm && 'group' in confirm) return t.fileProjectGroupDeleteTitle(confirm.group.name);
    return '';
  }

  function confirmBody(): string {
    if (confirm === 'leave') {
      return owner
        ? `${t.fileProjectLeaveBody} ${t.fileProjectLeaveOwnerBody}`
        : t.fileProjectLeaveBody;
    }
    if (confirm === 'delete') return t.fileProjectDeleteBody;
    if (confirm && 'member' in confirm) return t.fileProjectRemoveBody;
    return '';
  }

  function confirmLabel(): string {
    if (confirm === 'leave') return t.fileProjectLeave;
    if (confirm === 'delete') return t.fileProjectDelete;
    if (confirm && 'member' in confirm) return t.fileProjectRemoveMember;
    return t.fileProjectGroupDelete;
  }

  function runConfirmed() {
    const what = confirm;
    setConfirm(null);
    if (what === 'leave') {
      void (async () => {
        try {
          await api.removeFileProjectMember(projectId, userId);
          onChanged();
          onBack();
        } catch (err) {
          fail(err);
        }
      })();
    } else if (what === 'delete') {
      void (async () => {
        try {
          await api.deleteFileProject(projectId);
          onChanged();
          onBack();
        } catch (err) {
          fail(err);
        }
      })();
    } else if (what && 'member' in what) {
      void change(() => api.removeFileProjectMember(projectId, what.member));
    } else if (what && 'group' in what) {
      void change(() => api.deleteChatGroup(what.group.id));
    }
  }

  return (
    <>
      <Button type="button" onClick={onBack} sx={{ mb: 2 }}>
        {t.fileProjectsBack}
      </Button>
      <PageTitle
        title={project.name}
        subtitle={`${t.fileProjectRoleLabel}: ${roleLabel(t, project.role)}`}
        action={
          isSelfMember ? (
            <Button type="button" variant="outlined" onClick={() => setConfirm('leave')}>
              {t.fileProjectLeave}
            </Button>
          ) : undefined
        }
      />
      {error && (
        <Alert severity="error" sx={{ mb: 2 }}>
          {error}
        </Alert>
      )}
      <Stack spacing={3}>
        {owner && (
          <Panel titleId="file-project-name-title" title={t.fileProjectRename}>
            <Box
              component="form"
              onSubmit={(event: SubmitEvent<HTMLFormElement>) => {
                event.preventDefault();
                void change(() => api.renameFileProject(projectId, renameValue.trim()));
              }}
              sx={{ display: 'flex', gap: 1.5, alignItems: 'flex-start' }}
            >
              <Field
                id="file-project-rename"
                label={t.fileProjectNameLabel}
                size="small"
                value={renameValue}
                onChange={(event) => setRenameValue(event.target.value)}
              />
              <Button
                type="submit"
                variant="contained"
                disabled={!renameValue.trim() || renameValue.trim() === project.name}
              >
                {t.fileProjectSave}
              </Button>
            </Box>
          </Panel>
        )}

        <Panel titleId="file-project-members-title" title={t.fileProjectMembersTitle}>
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>{t.fileProjectMemberColName}</TableCell>
                <TableCell>{t.fileProjectMemberColRole}</TableCell>
                <TableCell>{t.fileProjectMemberColSince}</TableCell>
                <TableCell />
              </TableRow>
            </TableHead>
            <TableBody>
              {members.map((member) => (
                <TableRow key={member.user_id}>
                  <TableCell>{member.name}</TableCell>
                  <TableCell>
                    {owner && member.user_id !== userId ? (
                      <RoleSelect
                        t={t}
                        id={`file-project-role-${member.user_id}`}
                        label={`${t.fileProjectRoleLabel} ${member.name}`}
                        value={member.role}
                        roles={ALL_ROLES}
                        onChange={(role) =>
                          void change(() =>
                            api.setFileProjectMemberRole(projectId, member.user_id, role),
                          )
                        }
                      />
                    ) : (
                      roleLabel(t, member.role)
                    )}
                  </TableCell>
                  <TableCell>{formatDate(member.joined_at, '')}</TableCell>
                  <TableCell align="right">
                    {owner && member.user_id !== userId && (
                      <Button
                        type="button"
                        size="small"
                        color="error"
                        aria-label={`${t.fileProjectRemoveMember} ${member.name}`}
                        onClick={() => setConfirm({ member: member.user_id, name: member.name })}
                      >
                        {t.fileProjectRemoveMember}
                      </Button>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>

          {owner && (
            <Box component="form" onSubmit={submitAddMember} sx={{ mt: 3 }}>
              <Typography component="h3" variant="subtitle1" sx={{ mb: 1 }}>
                {t.fileProjectAddMemberTitle}
              </Typography>
              <Box
                sx={{
                  display: 'grid',
                  gridTemplateColumns: 'minmax(0, 320px) auto auto',
                  gap: 1.5,
                  alignItems: 'start',
                }}
              >
                <SearchableSelect
                  id="file-project-candidate"
                  label={t.fileProjectCandidateLabel}
                  value={candidateId}
                  onChange={setCandidateId}
                  options={candidates.map((c) => ({ value: c.id, label: c.name }))}
                  helperText={
                    candidates.length === 0
                      ? t.fileProjectCandidatesEmpty
                      : t.fileProjectCandidateHint
                  }
                />
                <RoleSelect
                  t={t}
                  id="file-project-add-role"
                  label={t.fileProjectRoleLabel}
                  value={addRole}
                  roles={ASSIGNABLE_ROLES}
                  onChange={setAddRole}
                />
                <Button type="submit" variant="contained" disabled={!candidateId}>
                  {t.fileProjectAddMember}
                </Button>
              </Box>
            </Box>
          )}
        </Panel>

        {owner && (
          <Panel titleId="file-project-invites-title" title={t.fileProjectInviteTitle}>
            <Box component="form" onSubmit={submitInvite}>
              <Box
                sx={{
                  display: 'grid',
                  gridTemplateColumns: 'minmax(0, 320px) auto auto',
                  gap: 1.5,
                  alignItems: 'start',
                }}
              >
                <Field
                  id="file-project-invite-email"
                  label={t.fileProjectInviteEmailLabel}
                  type="email"
                  size="small"
                  value={inviteEmail}
                  onChange={(event) => {
                    setInviteEmail(event.target.value);
                    setInviteNote(false);
                  }}
                />
                <RoleSelect
                  t={t}
                  id="file-project-invite-role"
                  label={t.fileProjectRoleLabel}
                  value={inviteRole}
                  roles={ASSIGNABLE_ROLES}
                  onChange={setInviteRole}
                />
                <Button type="submit" variant="contained" disabled={!inviteEmail.trim()}>
                  {t.fileProjectInviteSend}
                </Button>
              </Box>
            </Box>
            {inviteNote && (
              <Alert severity="info" sx={{ mt: 2 }}>
                {t.fileProjectInviteSent}
              </Alert>
            )}
            <Typography component="h3" variant="subtitle1" sx={{ mt: 3, mb: 1 }}>
              {t.fileProjectInvitesTitle}
            </Typography>
            {invites.length === 0 ? (
              <Typography color="text.secondary">{t.fileProjectInvitesEmpty}</Typography>
            ) : (
              <Table size="small">
                <TableBody>
                  {invites.map((invite) => (
                    <TableRow key={invite.id}>
                      <TableCell>{invite.email}</TableCell>
                      <TableCell>{roleLabel(t, invite.role)}</TableCell>
                      <TableCell>
                        {t.fileProjectInviteExpires(formatDate(invite.expires_at, ''))}
                      </TableCell>
                      <TableCell align="right">
                        <Button
                          type="button"
                          size="small"
                          color="error"
                          aria-label={`${t.fileProjectInviteRevoke} ${invite.email}`}
                          onClick={() =>
                            void change(() => api.revokeFileProjectInvite(projectId, invite.id))
                          }
                        >
                          {t.fileProjectInviteRevoke}
                        </Button>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </Panel>
        )}

        {owner && (
          <Panel
            titleId="file-project-storage-title"
            title={t.fileProjectStorageTitle}
            subtitle={t.fileProjectStorageHelp}
          >
            <Box sx={{ display: 'flex', gap: 1.5, alignItems: 'flex-start' }}>
              <SelectField
                id="file-project-storage"
                label={t.fileProjectStorageLabel}
                size="small"
                value={storageValue}
                onChange={(event) => setStorageValue(event.target.value)}
                sx={{ minWidth: 280 }}
              >
                <option value="">{t.fileProjectStorageDefault}</option>
                {servers.map((server) => (
                  <option key={server.id} value={server.id}>
                    {server.name}
                  </option>
                ))}
              </SelectField>
              <Button
                type="button"
                variant="contained"
                disabled={storageValue === (project.storage_server_id ?? '')}
                onClick={() =>
                  void change(
                    () => api.setFileProjectStorageServer(projectId, storageValue),
                    t.fileProjectStorageSaved,
                  )
                }
              >
                {t.fileProjectSave}
              </Button>
            </Box>
          </Panel>
        )}

        <Panel
          titleId="file-project-groups-title"
          title={t.fileProjectGroupsTitle}
          subtitle={t.fileProjectGroupsIntro}
        >
          {groups.length === 0 && (
            <Typography color="text.secondary">{t.fileProjectGroupsEmpty}</Typography>
          )}
          <Stack spacing={2}>
            {groups.map((group) => (
              <Box
                key={group.id}
                component="section"
                aria-label={group.name}
                sx={{ border: '1px solid var(--line)', borderRadius: 1, p: 1.5 }}
              >
                <Box sx={{ display: 'flex', justifyContent: 'space-between', gap: 1 }}>
                  {renaming?.id === group.id ? (
                    <Box
                      component="form"
                      onSubmit={(event: SubmitEvent<HTMLFormElement>) => {
                        event.preventDefault();
                        const name = renaming.value.trim();
                        setRenaming(null);
                        if (name && name !== group.name) {
                          void change(() => api.renameChatGroup(group.id, name));
                        }
                      }}
                      sx={{ display: 'flex', gap: 1 }}
                    >
                      <Field
                        id={`file-project-group-rename-${group.id}`}
                        label={t.fileProjectGroupNameLabel}
                        size="small"
                        autoFocus
                        value={renaming.value}
                        onChange={(event) =>
                          setRenaming({ id: group.id, value: event.target.value })
                        }
                      />
                      <Button type="submit" size="small" variant="contained">
                        {t.fileProjectSave}
                      </Button>
                      <Button type="button" size="small" onClick={() => setRenaming(null)}>
                        {t.cancel}
                      </Button>
                    </Box>
                  ) : (
                    <Typography component="h3" variant="subtitle1">
                      {group.name}
                    </Typography>
                  )}
                  {writer && renaming?.id !== group.id && (
                    <Stack direction="row" spacing={1}>
                      <Button
                        type="button"
                        size="small"
                        aria-label={`${t.fileProjectGroupRename} ${group.name}`}
                        onClick={() => setRenaming({ id: group.id, value: group.name })}
                      >
                        {t.fileProjectGroupRename}
                      </Button>
                      <Button
                        type="button"
                        size="small"
                        color="error"
                        aria-label={`${t.fileProjectGroupDelete} ${group.name}`}
                        onClick={() => setConfirm({ group })}
                      >
                        {t.fileProjectGroupDelete}
                      </Button>
                    </Stack>
                  )}
                </Box>
                {writer && (
                  <>
                    <Typography variant="caption" color="text.secondary">
                      {t.fileProjectGroupChatsLabel}
                    </Typography>
                    {assignable.length === 0 ? (
                      <Typography color="text.secondary">{t.fileProjectGroupChatsNone}</Typography>
                    ) : (
                      <Box sx={{ display: 'grid' }}>
                        {assignable.map((chat) => (
                          <FormControlLabel
                            key={chat.id}
                            control={
                              <Checkbox
                                size="small"
                                checked={groupChatIds(group).includes(chat.id)}
                                onChange={(event) =>
                                  toggleGroupChat(group, chat.id, event.target.checked)
                                }
                              />
                            }
                            label={chat.title.trim() || t.fileProjectChatUntitled}
                          />
                        ))}
                      </Box>
                    )}
                    <Button
                      type="button"
                      size="small"
                      variant="outlined"
                      disabled={groupEdits[group.id] === undefined}
                      aria-label={`${t.fileProjectGroupChatsSave} ${group.name}`}
                      onClick={() =>
                        void change(() => api.setChatGroupChats(group.id, groupChatIds(group)))
                      }
                    >
                      {t.fileProjectGroupChatsSave}
                    </Button>
                  </>
                )}
              </Box>
            ))}
          </Stack>
          {writer && (
            <Box
              component="form"
              onSubmit={submitCreateGroup}
              sx={{ display: 'flex', gap: 1.5, alignItems: 'flex-start', mt: 2 }}
            >
              <Field
                id="file-project-group-name"
                label={t.fileProjectGroupNameLabel}
                size="small"
                value={groupName}
                onChange={(event) => setGroupName(event.target.value)}
              />
              <Button type="submit" variant="contained" disabled={!groupName.trim()}>
                {t.fileProjectGroupCreate}
              </Button>
            </Box>
          )}
        </Panel>

        <Panel titleId="file-project-areas-title" title={t.fileProjectAreasTitle}>
          {areas.length === 0 ? (
            <Typography color="text.secondary">{t.fileProjectAreasEmpty}</Typography>
          ) : (
            <Table size="small">
              <TableBody>
                {areas.map((area) => (
                  <TableRow key={`${area.root}#${area.chat_id ?? ''}`}>
                    <TableCell sx={{ fontFamily: 'monospace' }}>{area.root}</TableCell>
                    <TableCell>
                      {area.chat_id
                        ? t.fileProjectAreaChat(
                            chats.find((chat) => chat.id === area.chat_id)?.title.trim() ||
                              t.fileProjectChatUntitled,
                          )
                        : ''}
                    </TableCell>
                    <TableCell>
                      {area.quota_bytes > 0
                        ? t.fileProjectAreaUsage(
                            formatBytes(area.used_bytes),
                            formatBytes(area.quota_bytes),
                          )
                        : t.fileProjectAreaUnlimited(formatBytes(area.used_bytes))}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </Panel>

        <Panel titleId="file-project-chats-title" title={t.fileProjectChatsTitle}>
          {sharedChats.length === 0 ? (
            <Typography color="text.secondary">{t.fileProjectChatsEmpty}</Typography>
          ) : (
            <Table size="small">
              <TableBody>
                {sharedChats.map((chat) => (
                  <TableRow key={chat.id}>
                    <TableCell>{chat.title.trim() || t.fileProjectChatUntitled}</TableCell>
                    <TableCell>{chatCreatorLabel(t, chat)}</TableCell>
                    <TableCell align="right">
                      <Button
                        type="button"
                        size="small"
                        aria-label={`${t.fileProjectChatOpen} ${chat.title.trim() || t.fileProjectChatUntitled}`}
                        onClick={() => onOpenChat(chat.id)}
                      >
                        {t.fileProjectChatOpen}
                      </Button>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </Panel>

        {owner && (
          <Box>
            <Button
              type="button"
              color="error"
              variant="outlined"
              onClick={() => setConfirm('delete')}
            >
              {t.fileProjectDelete}
            </Button>
          </Box>
        )}
      </Stack>

      <ConfirmDialog
        open={confirm !== null}
        title={confirmTitle()}
        body={confirmBody()}
        confirmLabel={confirmLabel()}
        cancelLabel={t.cancel}
        onConfirm={runConfirmed}
        onCancel={() => setConfirm(null)}
      />
    </>
  );
}
