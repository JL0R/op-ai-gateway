// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"sort"
)

// AreaCaller is who an area operation runs as: a user, or the system (the
// files loop's compaction, sweep and purge). The zero value is neither and
// reaches no area.
type AreaCaller struct {
	UserID string
	System bool
}

// AreaAccessFor resolves areaID for caller and reports whether caller may
// write it. It runs on every area operation, so a revoked access takes
// effect on the very next call. The system resolves every area, soft-deleted
// ones included, as writable (AreaAccess). A user resolves only a live area
// they own; any other area, a soft-deleted one and an unknown id are all
// ErrFilesNotFound, so the answer does not tell whether the area exists.
func (s *Service) AreaAccessFor(ctx context.Context, caller AreaCaller, areaID string) (AreaAccess, bool, error) {
	if caller.System {
		acc, err := s.AreaAccess(ctx, areaID)
		if err != nil {
			return AreaAccess{}, false, err
		}
		return acc, true, nil
	}
	if caller.UserID == "" {
		return AreaAccess{}, false, ErrFilesNotFound
	}
	area, err := s.fileAreaRow(ctx, areaID)
	if err != nil {
		return AreaAccess{}, false, err
	}
	if area.DeletedAt != nil || area.OwnerKind != AreaOwnerUser || area.OwnerID != caller.UserID {
		return AreaAccess{}, false, ErrFilesNotFound
	}
	acc, err := s.areaAccessOf(ctx, area)
	if err != nil {
		return AreaAccess{}, false, err
	}
	return acc, true, nil
}

// FileRoots lists the roots the file tools show userID. In a chat (chatID set)
// they are the chat's own (ChatAreaRoots: /me, the chat's groups, /chat). With
// chatID "" -- an external /mcp client, which has no chat -- they are /me and
// every /me/groups/<group> of the user, and no /chat. AreaID is filled for the
// roots whose area already exists.
func (s *Service) FileRoots(ctx context.Context, userID, chatID string) ([]AreaRoot, error) {
	if chatID != "" {
		return s.ChatAreaRoots(ctx, userID, chatID)
	}
	if err := s.RequireFilesModule(ctx); err != nil {
		return nil, err
	}
	if s.fileAreas == nil {
		return nil, ErrFilesModuleDisabled
	}
	roots := []AreaRoot{{Path: "/me", Scope: AreaScopeAll, Writable: true}}
	if s.chatGroups != nil {
		names, err := s.groupRootNames(ctx, userID)
		if err != nil {
			return nil, err
		}
		groupRoots := make([]AreaRoot, 0, len(names))
		for id, name := range names {
			groupRoots = append(groupRoots, AreaRoot{Path: "/me/groups/" + name, Scope: AreaScopeGroup, ScopeRef: id, Writable: true})
		}
		sort.Slice(groupRoots, func(i, j int) bool { return groupRoots[i].Path < groupRoots[j].Path })
		roots = append(roots, groupRoots...)
	}
	if err := s.fillRootAreaIDs(ctx, userID, roots); err != nil {
		return nil, err
	}
	return roots, nil
}
