// The tree of the chat file panel, drawn like a file browser: a header row and
// one row per entry with its name, size and modification time in fixed columns.
// The names are left-aligned and indented one step per level; folders open in
// place. One subtree per root, children listed lazily by the panel (this
// component only draws what it is given). A folder row takes dropped files; the
// drop handler decides what happens to them.

import { useId, useState } from 'react';
import type { DragEvent, ReactNode } from 'react';
import { Box, ButtonBase, Tooltip, Typography } from '@mui/material';
import {
  ChevronDown,
  ChevronRight,
  File as FileIcon,
  FileArchive,
  FileCode,
  FileImage,
  FileSpreadsheet,
  FileText,
  Folder,
  FolderOpen,
  Lock,
} from 'lucide-react';
import type { FileNode, FileRoot } from '../../api';
import type { Translation } from '../shared/types';
import { formatBytes } from '../shared/formatBytes';
import { baseName, parentPath } from './filePaths';

// One indentation step per level, in px; the chevron column is as wide.
const INDENT = 16;
const ROW_HEIGHT = 28;
// The size and the modification time columns, in px.
const COLUMNS = '1fr 60px 60px';

const EXT_ICONS: Record<string, typeof FileIcon> = {
  md: FileText,
  txt: FileText,
  pdf: FileText,
  doc: FileText,
  docx: FileText,
  png: FileImage,
  jpg: FileImage,
  jpeg: FileImage,
  gif: FileImage,
  webp: FileImage,
  svg: FileImage,
  csv: FileSpreadsheet,
  tsv: FileSpreadsheet,
  xls: FileSpreadsheet,
  xlsx: FileSpreadsheet,
  zip: FileArchive,
  gz: FileArchive,
  tar: FileArchive,
  '7z': FileArchive,
  json: FileCode,
  yaml: FileCode,
  yml: FileCode,
  py: FileCode,
  js: FileCode,
  ts: FileCode,
  tsx: FileCode,
  go: FileCode,
  sh: FileCode,
  html: FileCode,
  css: FileCode,
};

// The icon of an entry: an open or closed folder, else by file extension.
function entryIcon(node: FileNode, open: boolean): ReactNode {
  if (node.type === 'dir') {
    const Icon = open ? FolderOpen : Folder;
    return <Icon size={16} aria-hidden style={{ flexShrink: 0 }} />;
  }
  const dot = node.path.lastIndexOf('.');
  const ext = dot > node.path.lastIndexOf('/') ? node.path.slice(dot + 1).toLowerCase() : '';
  const Icon = EXT_ICONS[ext] ?? FileIcon;
  return <Icon size={16} aria-hidden style={{ flexShrink: 0 }} />;
}

// A modification time as a file browser shows it: the time for today, else the date.
function shortTime(value: string): string {
  const d = new Date(value);
  if (!value || Number.isNaN(d.getTime())) return '';
  const now = new Date();
  if (d.toDateString() === now.toDateString()) {
    return d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
  }
  return d.toLocaleDateString(undefined, { day: '2-digit', month: '2-digit', year: '2-digit' });
}

function dirNode(path: string): FileNode {
  return { path, type: 'dir', size: 0, mtime: '', exec: false, version: '' };
}

const cellSx = { textAlign: 'right', color: 'text.secondary', whiteSpace: 'nowrap' } as const;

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
  // Every row of a read-only root is described as read-only: a row's name is its
  // label alone, and the lock on the root row is only drawn.
  const readOnlyId = useId();

  function renderNode(
    node: FileNode,
    label: string,
    writable: boolean,
    depth: number,
    isRoot: boolean,
  ) {
    const isDir = node.type === 'dir';
    const open = isDir && expanded.has(node.path);
    const children = listing[node.path];
    const selected = selectedPath === node.path;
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
        aria-selected={selected}
        sx={{ listStyle: 'none' }}
      >
        <ButtonBase
          {...dropProps}
          aria-label={label}
          aria-describedby={writable ? undefined : readOnlyId}
          title={node.path}
          onClick={() => onSelect(node)}
          sx={{
            display: 'grid',
            gridTemplateColumns: COLUMNS,
            alignItems: 'center',
            justifyContent: 'stretch',
            columnGap: 1,
            width: '100%',
            height: ROW_HEIGHT,
            pr: 1,
            textAlign: 'left',
            borderRadius: 1,
            bgcolor: dropTarget === node.path || selected ? 'action.selected' : 'transparent',
            '&:hover': { bgcolor: selected ? 'action.selected' : 'action.hover' },
            '&.Mui-focusVisible': {
              outline: '2px solid',
              outlineColor: 'primary.main',
              outlineOffset: -2,
            },
          }}
        >
          <Box
            sx={{
              display: 'flex',
              alignItems: 'center',
              gap: 0.5,
              minWidth: 0,
              gridColumn: isRoot ? '1 / -1' : undefined,
              pl: `${4 + depth * INDENT}px`,
            }}
          >
            <Box sx={{ width: INDENT, display: 'flex', flexShrink: 0, color: 'text.secondary' }}>
              {isDir &&
                (open ? (
                  <ChevronDown size={14} aria-hidden />
                ) : (
                  <ChevronRight size={14} aria-hidden />
                ))}
            </Box>
            <Box sx={{ display: 'flex', color: isDir ? 'primary.main' : 'text.secondary' }}>
              {entryIcon(node, open)}
            </Box>
            <Typography variant="body2" noWrap sx={{ fontWeight: isRoot ? 600 : 400, minWidth: 0 }}>
              {label}
            </Typography>
            {isRoot && !writable && (
              <Tooltip title={t.filesPanelReadOnly}>
                <Box
                  component="span"
                  role="img"
                  aria-label={t.filesPanelReadOnly}
                  sx={{ display: 'flex', color: 'text.secondary', flexShrink: 0 }}
                >
                  <Lock size={12} aria-hidden />
                </Box>
              </Tooltip>
            )}
          </Box>
          {!isRoot && (
            <>
              <Typography variant="caption" aria-hidden sx={cellSx}>
                {isDir ? '' : formatBytes(node.size)}
              </Typography>
              <Typography variant="caption" aria-hidden sx={cellSx}>
                {shortTime(node.mtime)}
              </Typography>
            </>
          )}
        </ButtonBase>
        {open && children !== undefined && (
          <Box component="ul" role="group" sx={{ m: 0, p: 0 }}>
            {children.length === 0 && (
              <Typography
                component="li"
                variant="caption"
                color="text.secondary"
                sx={{
                  display: 'flex',
                  alignItems: 'center',
                  height: ROW_HEIGHT,
                  pl: `${4 + (depth + 1) * INDENT + INDENT + 4}px`,
                  listStyle: 'none',
                  fontStyle: 'italic',
                }}
              >
                {t.filesPanelFolderEmpty}
              </Typography>
            )}
            {children.map((child) =>
              renderNode(child, baseName(child.path), writable, depth + 1, false),
            )}
          </Box>
        )}
      </Box>
    );
  }

  return (
    <Box>
      <Box component="span" id={readOnlyId} hidden>
        {t.filesPanelReadOnly}
      </Box>
      <Box
        aria-hidden
        sx={{
          display: 'grid',
          gridTemplateColumns: COLUMNS,
          columnGap: 1,
          pr: 1,
          pl: `${4 + INDENT + 4}px`,
          py: 0.5,
          position: 'sticky',
          top: 0,
          zIndex: 1,
          bgcolor: 'background.paper',
          borderBottom: 1,
          borderColor: 'divider',
        }}
      >
        {[t.filesPanelColName, t.filesPanelColSize, t.filesPanelColModified].map((label, i) => (
          <Typography
            key={label}
            variant="caption"
            color="text.secondary"
            sx={{ fontWeight: 600, textAlign: i === 0 ? 'left' : 'right' }}
          >
            {label}
          </Typography>
        ))}
      </Box>
      <Box component="ul" role="tree" sx={{ m: 0, p: 0, pt: 0.5 }}>
        {roots.map((root) => renderNode(dirNode(root.path), root.path, root.writable, 0, true))}
      </Box>
    </Box>
  );
}
