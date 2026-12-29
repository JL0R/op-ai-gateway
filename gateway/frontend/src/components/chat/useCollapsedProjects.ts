// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useState } from 'react';
import { readStoredFlag, writeStoredFlag } from './usePersistedFlag';

// The per-browser key that remembers whether a project's chats are folded away in the sidebar.
export function projectCollapsedKey(projectId: string): string {
  return `op.chat.projectCollapsed.${projectId}`;
}

// Which chat sidebar projects are collapsed. A project nobody toggled in this browser starts
// expanded; a toggle is remembered best-effort (a storage that refuses keeps it for this page).
export function useCollapsedProjects(): {
  isCollapsed: (projectId: string) => boolean;
  toggle: (projectId: string) => void;
  expand: (projectId: string) => void;
} {
  // The toggles of this page, over what the browser remembered from earlier visits.
  const [toggled, setToggled] = useState<Record<string, boolean>>({});

  const isCollapsed = (projectId: string) =>
    toggled[projectId] ?? readStoredFlag(projectCollapsedKey(projectId));

  const set = useCallback((projectId: string, collapsed: boolean) => {
    writeStoredFlag(projectCollapsedKey(projectId), collapsed);
    setToggled((prev) => ({ ...prev, [projectId]: collapsed }));
  }, []);

  return {
    isCollapsed,
    toggle: (projectId) => set(projectId, !isCollapsed(projectId)),
    expand: (projectId) => {
      if (isCollapsed(projectId)) set(projectId, false);
    },
  };
}
