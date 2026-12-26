// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"op-ai-gateway/internal/store"
	"sort"
)

// FileProjectAreaDTO is one existing area of a project as a member sees it: the
// root it appears under, the chat a chat area belongs to, and its usage and
// quota in bytes (quota 0 is unlimited). It carries no file name.
type FileProjectAreaDTO struct {
	Root       string `json:"root"`
	Scope      string `json:"scope"`
	ChatID     string `json:"chat_id,omitempty"`
	UsedBytes  int64  `json:"used_bytes"`
	QuotaBytes int64  `json:"quota_bytes"`
}

// FileProjectAreas lists the live areas of a project the caller is a member of:
// the project-wide area, its group areas and the chat areas of the project chats
// the caller may read. The usage is the one the storage server last reported
// (what the admin list shows), the quota the one the area was created with
// (files_project_area_quota_bytes then). A non-member gets
// ErrFileProjectNotFound, like every project route.
func (s *Service) FileProjectAreas(ctx context.Context, userID, id string) ([]FileProjectAreaDTO, error) {
	if err := s.projectsReady(ctx); err != nil {
		return nil, err
	}
	p, _, err := s.memberProject(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	if s.fileAreas == nil {
		return nil, ErrFilesModuleDisabled
	}
	areas, err := s.fileAreas.FileAreasByOwner(ctx, AreaOwnerProject, p.ID)
	if err != nil {
		return nil, err
	}
	var groupNames map[string]string
	if s.chatGroups != nil {
		if groupNames, err = s.groupRootNames(ctx, AreaOwnerProject, p.ID); err != nil {
			return nil, err
		}
	}
	// The root segment is the project's own name as the roots list shows it.
	_, names, err := s.projectRootNames(ctx, userID)
	if err != nil {
		return nil, err
	}
	base := "/project/" + names[p.ID]
	out := make([]FileProjectAreaDTO, 0, len(areas))
	for _, a := range areas {
		if dto, ok := s.projectAreaDTO(ctx, userID, base, groupNames, a); ok {
			out = append(out, dto)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Root != out[j].Root {
			return out[i].Root < out[j].Root
		}
		return out[i].ChatID < out[j].ChatID
	})
	return out, nil
}

// projectAreaDTO is the entry of area a under the project root base, and
// false for an area the list leaves out: an orphaned group area, a chat area
// userID may not read, an unknown scope.
func (s *Service) projectAreaDTO(ctx context.Context, userID, base string, groupNames map[string]string, a store.FileArea) (FileProjectAreaDTO, bool) {
	dto := FileProjectAreaDTO{Scope: a.Scope, UsedBytes: a.UsedBytes, QuotaBytes: a.QuotaBytes}
	switch a.Scope {
	case AreaScopeAll:
		dto.Root = base
	case AreaScopeGroup:
		name, ok := groupNames[a.ScopeRef]
		if !ok {
			return FileProjectAreaDTO{}, false // orphaned; the sweep soft-deletes it
		}
		dto.Root = base + "/groups/" + name
	case AreaScopeChat:
		if !s.mayReadProjectChat(ctx, userID, a.ScopeRef) {
			return FileProjectAreaDTO{}, false
		}
		dto.Root, dto.ChatID = base+"/chat", a.ScopeRef
	default:
		return FileProjectAreaDTO{}, false
	}
	return dto, true
}

// mayReadProjectChat reports whether userID may read the chat (false for a chat
// that no longer exists).
func (s *Service) mayReadProjectChat(ctx context.Context, userID, chatID string) bool {
	meta, err := s.chats.ChatMetaByID(ctx, chatID)
	if err != nil {
		return false
	}
	read, _, err := s.chatAccess(ctx, userID, meta)
	return err == nil && read
}
