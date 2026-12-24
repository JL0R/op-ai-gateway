// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useRef, useState, type SubmitEvent } from 'react';
import {
  Alert,
  Box,
  Button,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
} from '@mui/material';
import type { FileProject } from '../../api';
import type { PortalApi, Translation } from '../shared/types';
import { Field } from '../shared/Field';
import { PageTitle } from '../shared/PageTitle';
import { Panel } from '../shared/Panel';
import { useToast } from '../shared/ToastProvider';
import { formatPortalError } from '../shared/format';
import { FileProjectDetail, type FileProjectDetailApi } from './FileProjectDetail';

type Api = FileProjectDetailApi &
  Pick<PortalApi, 'listFileProjects' | 'createFileProject' | 'acceptFileProjectInvite'>;

function roleLabel(t: Translation, role: string): string {
  if (role === 'owner') return t.fileProjectRoleOwner;
  if (role === 'writer') return t.fileProjectRoleWriter;
  return t.fileProjectRoleReader;
}

/**
 * The Projects page: the caller's shared file projects, a form to start one and, once one is
 * chosen, its detail page. A mailed invite link opens this page with its token: the token is
 * accepted once, then the project it was for opens.
 */
export function FileProjectView({
  t,
  api,
  userId,
  inviteToken,
  onInviteHandled,
  onChanged,
  onOpenChat,
}: Readonly<{
  t: Translation;
  api: Api;
  userId: string;
  // The token of the invite link this page was opened with (null: none, or already handled).
  inviteToken: string | null;
  onInviteHandled: () => void;
  onChanged: () => void;
  onOpenChat: (chatId: string) => void;
}>) {
  const { showError, showSuccess } = useToast();
  const [projects, setProjects] = useState<FileProject[] | null>(null);
  const [error, setError] = useState('');
  const [openId, setOpenId] = useState<string | null>(null);
  const [newName, setNewName] = useState('');
  const [accepting, setAccepting] = useState(false);
  // A token is single-use: StrictMode's double effect or a re-render must not send it twice.
  const acceptedTokenRef = useRef<string | null>(null);

  const reload = useCallback(async () => {
    try {
      setProjects(await api.listFileProjects());
      setError('');
    } catch (err) {
      setError(formatPortalError(err, t));
    }
  }, [api, t]);

  useEffect(() => {
    void reload();
  }, [reload]);

  useEffect(() => {
    if (!inviteToken || acceptedTokenRef.current === inviteToken) return;
    acceptedTokenRef.current = inviteToken;
    setAccepting(true);
    void (async () => {
      try {
        const project = await api.acceptFileProjectInvite(inviteToken);
        showSuccess(t.fileProjectAccepted(project.name));
        onChanged();
        await reload();
        setOpenId(project.id);
      } catch (err) {
        showError(formatPortalError(err, t));
      } finally {
        setAccepting(false);
        onInviteHandled();
      }
    })();
  }, [inviteToken, api, t, showSuccess, showError, onChanged, onInviteHandled, reload]);

  function submitCreate(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    const name = newName.trim();
    if (!name) return;
    void (async () => {
      try {
        const project = await api.createFileProject(name);
        setNewName('');
        onChanged();
        await reload();
        setOpenId(project.id);
      } catch (err) {
        showError(formatPortalError(err, t));
      }
    })();
  }

  if (openId) {
    return (
      <FileProjectDetail
        t={t}
        api={api}
        projectId={openId}
        userId={userId}
        onBack={() => {
          setOpenId(null);
          void reload();
        }}
        onChanged={onChanged}
        onOpenChat={onOpenChat}
      />
    );
  }

  return (
    <>
      <PageTitle title={t.fileProjects} subtitle={t.fileProjectsIntro} />
      {accepting && (
        <Alert severity="info" sx={{ mb: 2 }}>
          {t.fileProjectAccepting}
        </Alert>
      )}
      {error && (
        <Alert severity="error" sx={{ mb: 2 }}>
          {error}
        </Alert>
      )}
      <Panel titleId="file-projects-list-title" title={t.fileProjects}>
        {projects !== null && projects.length === 0 && <p>{t.fileProjectsEmpty}</p>}
        {projects !== null && projects.length > 0 && (
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>{t.fileProjectNameLabel}</TableCell>
                <TableCell>{t.fileProjectRoleLabel}</TableCell>
                <TableCell>{t.fileProjectMembersTitle}</TableCell>
                <TableCell />
              </TableRow>
            </TableHead>
            <TableBody>
              {projects.map((project) => (
                <TableRow key={project.id}>
                  <TableCell>{project.name}</TableCell>
                  <TableCell>{roleLabel(t, project.role)}</TableCell>
                  <TableCell>{project.members.length}</TableCell>
                  <TableCell align="right">
                    <Button
                      type="button"
                      size="small"
                      aria-label={`${t.fileProjectChatOpen} ${project.name}`}
                      onClick={() => setOpenId(project.id)}
                    >
                      {t.fileProjectChatOpen}
                    </Button>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        <Box
          component="form"
          onSubmit={submitCreate}
          sx={{ display: 'flex', gap: 1.5, alignItems: 'flex-start', mt: 3 }}
        >
          <Field
            id="file-project-new-name"
            label={t.fileProjectNameLabel}
            size="small"
            value={newName}
            onChange={(event) => setNewName(event.target.value)}
          />
          <Button type="submit" variant="contained" disabled={!newName.trim()}>
            {t.fileProjectCreate}
          </Button>
        </Box>
      </Panel>
    </>
  );
}
