// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The tree of the chat file panel: one subtree per root, children listed lazily
// by the panel (this component only draws what it is given). A folder row takes
// dropped files; the drop handler decides what happens to them.

import { useState } from 'react';
import type { DragEvent } from 'react';
import { Box, ButtonBase, Typography } from '@mui/material';
import { ChevronDown, ChevronRight, File as FileIcon, Folder } from 'lucide-react';
import type { FileNode, FileRoot } from '../../api';
import type { Translation } from '../shared/types';
import { baseName, parentPath } from './filePaths';

// The open/closed marker of a directory row.
function DirChevron({ open }: Readonly<{ open: boolean }>) {
  return open ? <ChevronDown size={14} aria-hidden /> : <ChevronRight size={14} aria-hidden />;
}

function dirNode(path: string): FileNode {
  return { path, type: 'dir', size: 0, mtime: '', exec: false, version: '' };
}

export function FileTree({
  t,
  roots,
  listing,
  expanded,
  selectedPath,
  onSelect,
  onDropFiles,
}: Readonly<{
  t: Translation;
  roots: FileRoot[];
  // Children of every folder listed so far, by folder path.
  listing: Readonly<Record<string, FileNode[] | undefined>>;
  expanded: ReadonlySet<string>;
  selectedPath: string | null;
  // A click on a row: the panel selects it and, for a folder, toggles it.
  onSelect: (node: FileNode) => void;
  onDropFiles: (dir: FileNode, files: File[]) => void;
}>) {
  const [dropTarget, setDropTarget] = useState<string | null>(null);

  function renderNode(node: FileNode, label: string, writable: boolean, depth: number) {
    const isDir = node.type === 'dir';
    const open = isDir && expanded.has(node.path);
    const children = listing[node.path];
    // A file row takes a drop too (the browser would open the file otherwise): the
    // files go into the folder that holds it.
    const target = isDir ? node : dirNode(parentPath(node.path));
    const dropProps = {
      onDragOver: (e: DragEvent) => {
        e.preventDefault();
        setDropTarget(target.path);
      },
      onDragLeave: () => setDropTarget((cur) => (cur === target.path ? null : cur)),
      onDrop: (e: DragEvent) => {
        e.preventDefault();
        e.stopPropagation();
        setDropTarget(null);
        const files = Array.from(e.dataTransfer.files);
        if (files.length > 0) onDropFiles(target, files);
      },
    };
    return (
      <Box
        component="li"
        key={node.path}
        role="treeitem"
        aria-expanded={isDir ? open : undefined}
        aria-selected={selectedPath === node.path}
        sx={{ listStyle: 'none' }}
      >
        <Box
          {...dropProps}
          sx={{
            display: 'flex',
            alignItems: 'center',
            gap: 0.5,
            pl: depth * 1.5,
            bgcolor:
              dropTarget === node.path || selectedPath === node.path
                ? 'action.selected'
                : 'transparent',
          }}
        >
          <ButtonBase
            onClick={() => onSelect(node)}
            sx={{ display: 'flex', gap: 0.5, py: 0.25, textAlign: 'left', flex: 1, minWidth: 0 }}
          >
            {isDir ? <DirChevron open={open} /> : <Box sx={{ width: 14 }} />}
            {isDir ? <Folder size={14} aria-hidden /> : <FileIcon size={14} aria-hidden />}
            <Typography variant="body2" noWrap>
              {label}
            </Typography>
          </ButtonBase>
          {!writable && (
            <Typography variant="caption" color="text.secondary">
              {t.filesPanelReadOnly}
            </Typography>
          )}
        </Box>
        {open && children !== undefined && (
          <Box component="ul" role="group" sx={{ m: 0, p: 0 }}>
            {children.length === 0 && (
              <Typography
                component="li"
                variant="caption"
                color="text.secondary"
                sx={{ pl: (depth + 1) * 1.5 + 2.5, listStyle: 'none' }}
              >
                {t.filesPanelFolderEmpty}
              </Typography>
            )}
            {children.map((child) => renderNode(child, baseName(child.path), writable, depth + 1))}
          </Box>
        )}
      </Box>
    );
  }

  return (
    <Box component="ul" role="tree" sx={{ m: 0, p: 0 }}>
      {roots.map((root) => renderNode(dirNode(root.path), root.path, root.writable, 0))}
    </Box>
  );
}
