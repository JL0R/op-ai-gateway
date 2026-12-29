// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState, type KeyboardEvent, type ReactNode } from 'react';
import {
  Box,
  Button,
  ButtonBase,
  Divider,
  List,
  ListItem,
  ListItemButton,
  ListItemText,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import ContentCopyIcon from '@mui/icons-material/ContentCopyOutlined';
import DeleteOutlineIcon from '@mui/icons-material/DeleteOutlined';
import EditOutlinedIcon from '@mui/icons-material/EditOutlined';
import ChevronLeftIcon from '@mui/icons-material/ChevronLeft';
import ChevronRightIcon from '@mui/icons-material/ChevronRight';
import ExpandMoreIcon from '@mui/icons-material/ExpandMore';
import GroupsOutlinedIcon from '@mui/icons-material/GroupsOutlined';
import LockOutlinedIcon from '@mui/icons-material/LockOutlined';
import type { ChatSummary } from '../../api';
import type { Translation } from '../shared/types';
import { IconAction } from '../shared/IconAction';
import { ConfirmDialog } from '../shared/ConfirmDialog';
import { useChatStore } from './ChatStore';
import { useCollapsedProjects } from './useCollapsedProjects';

/**
 * Distance from the title's right edge to the first icon: the cluster covers
 * 106px of the row (three `size="small"` icon buttons at 30px plus MUI's 16px
 * inset), and the title's own box ends 20px short of the row (the button's
 * gutter plus the row margin). Measured in the browser, not derived by faith.
 */
const ROW_ACTIONS_STRIP = 86;
/**
 * Runway the title fades out over, left of that strip. The fade has to be
 * *finished* where the icons begin — spreading it across the icons instead
 * leaves the name half-opaque underneath them.
 */
const TITLE_FADE_RUNWAY = 24;
/** Class the fade rule targets on the title. */
const ROW_TITLE_CLASS = 'op-chat-row-title';

/**
 * Fade applied to the title while the row's actions are visible. Masking the
 * text, rather than putting a filled backdrop under the icons, keeps this free
 * of any colour that would have to track the active theme: a backdrop built
 * from `--sidebar` cannot be opaque in Matrix (that token is deliberately 90%
 * translucent, so the title reads straight through it) and cannot match a
 * hovered row either, because MUI paints its own hover tint underneath.
 */
const TITLE_FADE_MASK = `linear-gradient(to right, #000 calc(100% - ${
  ROW_ACTIONS_STRIP + TITLE_FADE_RUNWAY
}px), transparent calc(100% - ${ROW_ACTIONS_STRIP}px))`;

const TITLE_FADE = {
  maskImage: TITLE_FADE_MASK,
  WebkitMaskImage: TITLE_FADE_MASK,
} as const;
/** The heading of a sidebar section (the personal chats, one project). */
const sectionHeadingSx = {
  px: 1.5,
  py: 0.5,
  fontSize: 12,
  fontWeight: 700,
  textTransform: 'uppercase',
  letterSpacing: 0.4,
  color: 'var(--muted)',
} as const;
/** The dot marking a chat (or a collapsed project holding one) that awaits an approval. */
const approvalDotSx = {
  flex: '0 0 auto',
  width: 10,
  height: 10,
  borderRadius: '50%',
  bgcolor: 'var(--warning, #ed6c02)',
} as const;
/** The pulse marking a running chat (or a collapsed project holding one). */
const runningDotSx = {
  flex: '0 0 auto',
  width: 8,
  height: 8,
  borderRadius: '50%',
  bgcolor: 'var(--brand-primary)',
  animation: 'op-chat-pulse 1.4s ease-in-out infinite',
  '@keyframes op-chat-pulse': {
    '0%, 100%': { opacity: 1 },
    '50%': { opacity: 0.35 },
  },
} as const;
/** Class the row's hover/focus rules target. */
const ROW_ACTIONS_CLASS = 'op-chat-row-actions';

/**
 * The small line under a project chat's title: "shared" (or "read-only" for a reader), and who
 * wrote it ("by Name", "former member" once the creator left). A personal chat has none.
 */
function chatBadge(chat: ChatSummary, t: Translation): string {
  if (!chat.project_id) return '';
  const parts: string[] = [];
  if (chat.can_write === false) parts.push(t.chatReadOnlyBadge);
  else if (chat.shared) parts.push(t.chatSharedBadge);
  if (chat.creator_name) parts.push(t.chatProjectCreatorBy(chat.creator_name));
  else if (chat.former_member) parts.push(t.fileProjectChatFormerMember);
  return parts.join(' · ');
}

/**
 * Collapsible left rail listing the user's persistent chats. Mirrors the
 * NavSidebar width-transition pattern (`var(--sidebar)` theming, icon-only when
 * collapsed). Reads the multi-chat surface directly from the store; the parent
 * owns only the collapsed flag (persisted in localStorage).
 */
export function ChatSidebar({
  t,
  collapsed,
  onToggleCollapse,
}: Readonly<{
  t: Translation;
  collapsed: boolean;
  onToggleCollapse: () => void;
}>) {
  const c = useChatStore();
  const { refreshChats, refreshFileProjects } = c;
  // The list the page opened with may predate the shared chats other members started and the
  // projects the caller joined since; read both again whenever the sidebar mounts.
  useEffect(() => {
    refreshChats();
    refreshFileProjects();
  }, [refreshChats, refreshFileProjects]);
  const [renamingId, setRenamingId] = useState<string | null>(null);
  const [renameValue, setRenameValue] = useState('');
  const [pendingDeleteId, setPendingDeleteId] = useState<string | null>(null);
  const collapsedProjects = useCollapsedProjects();

  function startRename(id: string, currentTitle: string) {
    setRenamingId(id);
    setRenameValue(currentTitle);
  }

  function commitRename() {
    if (renamingId) {
      const trimmed = renameValue.trim();
      if (trimmed) c.renameChat(renamingId, trimmed);
    }
    setRenamingId(null);
    setRenameValue('');
  }

  function cancelRename() {
    setRenamingId(null);
    setRenameValue('');
  }

  function onRenameKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if (event.key === 'Enter') {
      event.preventDefault();
      commitRename();
    } else if (event.key === 'Escape') {
      event.preventDefault();
      cancelRename();
    }
  }

  if (collapsed) {
    return (
      <Box
        component="nav"
        aria-label={t.chatSidebarLabel}
        sx={{
          flex: '0 0 auto',
          width: 56,
          transition: 'width 180ms ease',
          display: 'flex',
          flexDirection: 'column',
          alignItems: 'center',
          gap: 1,
          py: 1.5,
          bgcolor: 'var(--sidebar)',
          border: '1px solid var(--line)',
          borderRadius: '10px',
        }}
      >
        <IconAction
          label={t.chatExpandList}
          icon={<ChevronRightIcon fontSize="small" />}
          onClick={onToggleCollapse}
        />
        <IconAction label={t.chatNewChat} icon={<AddIcon fontSize="small" />} onClick={c.newChat} />
      </Box>
    );
  }

  // One chat row: the title with its badges (running, awaiting approval, shared, read-only) and
  // the row actions. A project reader cannot rename or delete.
  function renderRow(chat: ChatSummary) {
    const isActive = chat.id === c.activeChatId;
    const title = chat.title.trim() || t.chatUntitled;
    if (renamingId === chat.id) {
      return (
        <ListItem key={chat.id} disablePadding sx={{ px: 1, py: 0.5 }}>
          <TextField
            autoFocus
            fullWidth
            size="small"
            slotProps={{ htmlInput: { 'aria-label': t.chatRename } }}
            value={renameValue}
            onChange={(event) => setRenameValue(event.target.value)}
            onKeyDown={onRenameKeyDown}
            onBlur={commitRename}
          />
        </ListItem>
      );
    }
    const isRunning = c.isChatRunning(chat.id);
    const readOnly = chat.can_write === false;
    // Only the creator deletes a project chat, and only while they may write it.
    const cannotDelete = chat.project_id ? !(chat.is_creator && chat.can_write) : false;
    const badge = chatBadge(chat, t);
    return (
      <ListItem
        key={chat.id}
        disablePadding
        sx={{
          // MUI reserves 48px on the right for a single-icon
          // secondaryAction. The actions here are hidden until hover and
          // may sit above the title once shown, so that space is pure
          // waste — give the name the full row and keep the button's
          // normal gutter. MUI emits its 48px as a child rule of the list
          // item, so the override has to be written the same way; setting
          // paddingRight on the button itself loses to it.
          '& > .MuiListItemButton-root': { paddingRight: 2 },
          // Reveal on hover, and on focus-within so the actions stay
          // reachable by keyboard. They are transparent rather than
          // display:none for the same reason: a hidden element cannot be
          // tabbed to in the first place.
          [`&:hover .${ROW_ACTIONS_CLASS}, &:focus-within .${ROW_ACTIONS_CLASS}`]: {
            opacity: 1,
            pointerEvents: 'auto',
          },
          // The icons are allowed to sit above the title, so the title
          // gives way underneath them for as long as they are shown.
          [`&:hover .${ROW_TITLE_CLASS}, &:focus-within .${ROW_TITLE_CLASS}`]: TITLE_FADE,
          // A touch device has no hover state to enter, which would leave
          // the actions permanently unreachable — keep them visible there.
          '@media (hover: none)': {
            [`& .${ROW_ACTIONS_CLASS}`]: { opacity: 1, pointerEvents: 'auto' },
            [`& .${ROW_TITLE_CLASS}`]: TITLE_FADE,
          },
        }}
        secondaryAction={
          <Stack
            className={ROW_ACTIONS_CLASS}
            data-testid="chat-row-actions"
            direction="row"
            sx={{
              gap: 0,
              opacity: 0,
              pointerEvents: 'none',
              transition: 'opacity 120ms ease',
            }}
          >
            <IconAction
              label={t.chatCopyId}
              icon={<ContentCopyIcon fontSize="small" />}
              onClick={() => void navigator.clipboard?.writeText(chat.id).catch(() => {})}
            />
            <IconAction
              label={t.chatRename}
              icon={<EditOutlinedIcon fontSize="small" />}
              onClick={() => startRename(chat.id, chat.title)}
              disabled={isRunning || readOnly}
            />
            <IconAction
              label={t.chatDelete}
              icon={<DeleteOutlineIcon fontSize="small" />}
              color="error"
              onClick={() => setPendingDeleteId(chat.id)}
              disabled={isRunning || readOnly || cannotDelete}
            />
          </Stack>
        }
      >
        <ListItemButton
          selected={isActive}
          aria-current={isActive ? 'true' : undefined}
          onClick={() => c.selectChat(chat.id)}
          onDoubleClick={() => !isRunning && !readOnly && startRename(chat.id, chat.title)}
          sx={{
            borderRadius: '8px',
            mx: 0.5,
            gap: 1,
            color: 'var(--nav-text)',
            '&.Mui-selected, &.Mui-selected:hover': {
              bgcolor: 'var(--sidebar-active)',
              color: 'var(--nav-active-text)',
            },
          }}
        >
          <ListItemText
            primary={title}
            secondary={badge || undefined}
            slotProps={{
              secondary: {
                sx: {
                  fontSize: 11,
                  color: 'inherit',
                  opacity: 0.7,
                  whiteSpace: 'nowrap',
                  overflow: 'hidden',
                  textOverflow: 'ellipsis',
                },
              },
              primary: {
                className: ROW_TITLE_CLASS,
                sx: {
                  fontWeight: isActive ? 700 : 500,
                  whiteSpace: 'nowrap',
                  overflow: 'hidden',
                  textOverflow: 'ellipsis',
                },
              },
            }}
          />
          {chat.pending_approval === true && (
            <Box
              component="span"
              data-testid={`chat-approval-${chat.id}`}
              role="img"
              aria-label={t.chatApprovalTitle}
              title={t.chatApprovalTitle}
              sx={approvalDotSx}
            />
          )}
          {isRunning && (
            <Box
              component="span"
              data-testid={`chat-running-${chat.id}`}
              aria-hidden="true"
              sx={runningDotSx}
            />
          )}
        </ListItemButton>
      </ListItem>
    );
  }

  const personalChats = c.chats.filter((chat) => !chat.project_id);
  // The project sections: every project the caller is in that they may start a chat in or that
  // holds a chat they see, then the projects of chats whose project is not (yet) listed.
  const projectSections: { id: string; name: string; canCreate: boolean; chats: ChatSummary[] }[] =
    [];
  for (const project of c.fileProjects) {
    const chats = c.chats.filter((chat) => chat.project_id === project.id);
    const canCreate = project.role !== 'reader';
    if (chats.length > 0 || canCreate) {
      projectSections.push({ id: project.id, name: project.name, canCreate, chats });
    }
  }
  for (const chat of c.chats) {
    const id = chat.project_id;
    if (id && !projectSections.some((section) => section.id === id)) {
      projectSections.push({
        id,
        name: t.fileProjects,
        canCreate: false,
        chats: c.chats.filter((other) => other.project_id === id),
      });
    }
  }

  let chatListBody: ReactNode;
  if (c.chatsLoading) {
    chatListBody = (
      <Typography role="status" sx={{ px: 1.5, py: 1, color: 'var(--muted)' }}>
        {t.loading}
      </Typography>
    );
  } else if (c.chats.length === 0 && projectSections.length === 0) {
    chatListBody = (
      <Typography sx={{ px: 1.5, py: 1, color: 'var(--muted)' }}>{t.chatListEmpty}</Typography>
    );
  } else {
    chatListBody = (
      <>
        {projectSections.map((section) => {
          const sectionCollapsed = collapsedProjects.isCollapsed(section.id);
          const listId = `chat-project-list-${section.id}`;
          // Folded away, the heading speaks for the rows it hides: an approval waiting or a run
          // going on in any of them stays visible.
          const awaitsApproval =
            sectionCollapsed && section.chats.some((chat) => chat.pending_approval === true);
          const running =
            sectionCollapsed && section.chats.some((chat) => c.isChatRunning(chat.id));
          return (
            <Box
              key={section.id}
              component="section"
              aria-label={section.name}
              data-testid={`chat-project-${section.id}`}
              sx={{ mt: 1 }}
            >
              <Stack direction="row" sx={{ alignItems: 'center', gap: 0.5 }}>
                <ButtonBase
                  aria-expanded={!sectionCollapsed}
                  aria-controls={listId}
                  onClick={() => collapsedProjects.toggle(section.id)}
                  sx={{
                    flex: '1 1 auto',
                    minWidth: 0,
                    justifyContent: 'flex-start',
                    gap: 0.5,
                    pl: 0.5,
                    borderRadius: '6px',
                    '&:hover, &.Mui-focusVisible': { bgcolor: 'var(--sidebar-active)' },
                  }}
                >
                  {sectionCollapsed ? (
                    <ChevronRightIcon fontSize="small" sx={{ color: 'var(--muted)' }} />
                  ) : (
                    <ExpandMoreIcon fontSize="small" sx={{ color: 'var(--muted)' }} />
                  )}
                  <Typography
                    component="span"
                    sx={{
                      ...sectionHeadingSx,
                      px: 0,
                      whiteSpace: 'nowrap',
                      overflow: 'hidden',
                      textOverflow: 'ellipsis',
                    }}
                  >
                    {section.name}
                  </Typography>
                </ButtonBase>
                {awaitsApproval && (
                  <Box
                    component="span"
                    data-testid={`chat-project-approval-${section.id}`}
                    role="img"
                    aria-label={t.chatApprovalTitle}
                    title={t.chatApprovalTitle}
                    sx={approvalDotSx}
                  />
                )}
                {running && (
                  <Box
                    component="span"
                    data-testid={`chat-project-running-${section.id}`}
                    aria-hidden="true"
                    sx={runningDotSx}
                  />
                )}
                {section.canCreate && (
                  <Stack direction="row" sx={{ flex: '0 0 auto' }}>
                    <IconAction
                      label={`${t.chatProjectNewShared} (${section.name})`}
                      icon={<GroupsOutlinedIcon fontSize="small" />}
                      onClick={() => {
                        collapsedProjects.expand(section.id);
                        c.newProjectChat(section.id, true);
                      }}
                    />
                    <IconAction
                      label={`${t.chatProjectNewPrivate} (${section.name})`}
                      icon={<LockOutlinedIcon fontSize="small" />}
                      onClick={() => {
                        collapsedProjects.expand(section.id);
                        c.newProjectChat(section.id, false);
                      }}
                    />
                  </Stack>
                )}
              </Stack>
              {!sectionCollapsed && (
                <List id={listId} disablePadding>
                  {section.chats.map(renderRow)}
                </List>
              )}
            </Box>
          );
        })}
        {projectSections.length > 0 && personalChats.length > 0 && (
          <Divider sx={{ mx: 1.5, my: 1, borderColor: 'var(--line)' }} />
        )}
        {personalChats.length > 0 && <List disablePadding>{personalChats.map(renderRow)}</List>}
      </>
    );
  }

  return (
    <Box
      component="nav"
      aria-label={t.chatSidebarLabel}
      sx={{
        flex: '0 0 auto',
        width: 260,
        transition: 'width 180ms ease',
        display: 'flex',
        flexDirection: 'column',
        minHeight: 0,
        bgcolor: 'var(--sidebar)',
        border: '1px solid var(--line)',
        borderRadius: '10px',
        overflow: 'hidden',
      }}
    >
      <Stack
        direction="row"
        sx={{
          alignItems: 'center',
          justifyContent: 'space-between',
          px: 1.5,
          py: 1,
          borderBottom: '1px solid var(--line)',
        }}
      >
        <Typography component="h2" sx={{ fontWeight: 700, fontSize: 16, color: 'var(--nav-text)' }}>
          {t.chatSidebarLabel}
        </Typography>
        <IconAction
          label={t.chatCollapseList}
          icon={<ChevronLeftIcon fontSize="small" />}
          onClick={onToggleCollapse}
        />
      </Stack>

      <Box sx={{ p: 1.5 }}>
        <Button
          fullWidth
          variant="outlined"
          size="small"
          startIcon={<AddIcon fontSize="small" />}
          onClick={c.newChat}
        >
          {t.chatNewChat}
        </Button>
      </Box>

      <Box sx={{ flex: 1, minHeight: 0, overflowY: 'auto', px: 0.5, pb: 1 }}>{chatListBody}</Box>

      <ConfirmDialog
        open={pendingDeleteId !== null}
        title={t.chatDeleteConfirm}
        confirmLabel={t.chatDelete}
        cancelLabel={t.chatCancel}
        onConfirm={() => {
          if (pendingDeleteId) c.deleteChat(pendingDeleteId);
          setPendingDeleteId(null);
        }}
        onCancel={() => setPendingDeleteId(null)}
      />
    </Box>
  );
}
