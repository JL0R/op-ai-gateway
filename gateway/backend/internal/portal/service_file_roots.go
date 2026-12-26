// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"sort"
	"strconv"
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
// ones included, as writable (AreaAccess). A user resolves a live area they
// own, or a live area of a live project they belong to: writable for a writer
// or the owner, read-only for a reader. A chat area of a project is reached
// only for a chat the user may see (a shared one, or one they created). Any
// other area, a soft-deleted one, one of a soft-deleted project, a removed
// member's and an unknown id are all ErrFilesNotFound, so the answer does not
// tell whether the area exists.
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
	if area.DeletedAt != nil {
		return AreaAccess{}, false, ErrFilesNotFound
	}
	writable, err := s.callerAreaRights(ctx, caller.UserID, area)
	if err != nil {
		return AreaAccess{}, false, err
	}
	acc, err := s.areaAccessOf(ctx, area)
	if err != nil {
		return AreaAccess{}, false, err
	}
	return acc, writable, nil
}

// callerAreaRights reports whether userID may write a live area; no access at
// all is ErrFilesNotFound.
func (s *Service) callerAreaRights(ctx context.Context, userID string, area store.FileArea) (bool, error) {
	switch area.OwnerKind {
	case AreaOwnerUser:
		if area.OwnerID != userID {
			return false, ErrFilesNotFound
		}
		return true, nil
	case AreaOwnerProject:
		_, role, err := s.projectRole(ctx, userID, area.OwnerID)
		if err != nil {
			return false, err
		}
		if area.Scope == AreaScopeChat {
			if err := s.checkProjectChat(ctx, userID, area.OwnerID, area.ScopeRef, ErrFilesNotFound); err != nil {
				return false, err
			}
		}
		return canWriteProject(role), nil
	}
	return false, ErrFilesNotFound
}

// FileRoots lists the roots the file tools show userID. In a chat (chatID set)
// they are the chat's own (ChatAreaRoots). With chatID "" -- an external /mcp
// client or the panel without a chat, which have no chat -- they are /me and
// every /me/groups/<group> of the user, and no /chat, then for every live
// project the user belongs to /project/<name> and its /project/<name>/groups/<group>.
// AreaID is filled for the roots whose area already exists.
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
		groupRoots, err := s.userGroupRoots(ctx, userID)
		if err != nil {
			return nil, err
		}
		roots = append(roots, groupRoots...)
	}
	projectRoots, err := s.membershipProjectRoots(ctx, userID)
	if err != nil {
		return nil, err
	}
	roots = append(roots, projectRoots...)
	if err := s.fillRootAreaIDs(ctx, userID, roots); err != nil {
		return nil, err
	}
	return roots, nil
}

// userGroupRoots lists every /me/groups/<name> root of the user, by path.
func (s *Service) userGroupRoots(ctx context.Context, userID string) ([]AreaRoot, error) {
	names, err := s.groupRootNames(ctx, AreaOwnerUser, userID)
	if err != nil {
		return nil, err
	}
	groupRoots := make([]AreaRoot, 0, len(names))
	for id, name := range names {
		groupRoots = append(groupRoots, AreaRoot{Path: "/me/groups/" + name, Scope: AreaScopeGroup, ScopeRef: id, Writable: true})
	}
	sortRootsByPath(groupRoots)
	return groupRoots, nil
}

func sortRootsByPath(roots []AreaRoot) {
	sort.Slice(roots, func(i, j int) bool { return roots[i].Path < roots[j].Path })
}

// projectRootNames lists the user's live projects by name, then id, and maps
// each to its root segment under /project. The name runs through
// safeGroupPathName; the second and later projects that map to one segment
// take the first free "<segment> (n)", n >= 2, in that order, so the same
// projects always get the same paths.
func (s *Service) projectRootNames(ctx context.Context, userID string) ([]store.FileProject, map[string]string, error) {
	if s.fileProjects == nil {
		return nil, map[string]string{}, nil
	}
	projects, err := s.fileProjects.FileProjectsOfUser(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	live := make([]store.FileProject, 0, len(projects))
	for _, p := range projects {
		if p.DeletedAt == nil {
			live = append(live, p)
		}
	}
	sort.Slice(live, func(i, j int) bool {
		if live[i].Name != live[j].Name {
			return live[i].Name < live[j].Name
		}
		return live[i].ID < live[j].ID
	})
	names := make(map[string]string, len(live))
	taken := make(map[string]bool, len(live))
	for _, p := range live {
		base := safeGroupPathName(p.Name)
		name := base
		for n := 2; taken[name]; n++ {
			name = base + " (" + strconv.Itoa(n) + ")"
		}
		names[p.ID], taken[name] = name, true
	}
	return live, names, nil
}

// projectRoot is the project-wide root of p; writable follows the role.
func projectRoot(name string, p store.FileProject, writable bool) AreaRoot {
	return AreaRoot{Path: "/project/" + name, Scope: AreaScopeAll, Writable: writable, OwnerKind: AreaOwnerProject, OwnerID: p.ID}
}

// projectGroupRoots lists the /project/<name>/groups/<group> roots of the
// project's groups for which keep is true (nil keeps all), by path.
func (s *Service) projectGroupRoots(ctx context.Context, projectName string, p store.FileProject, writable bool, keep func(groupID string) bool) ([]AreaRoot, error) {
	if s.chatGroups == nil {
		return nil, nil
	}
	names, err := s.groupRootNames(ctx, AreaOwnerProject, p.ID)
	if err != nil {
		return nil, err
	}
	var out []AreaRoot
	for id, name := range names {
		if keep != nil && !keep(id) {
			continue
		}
		out = append(out, AreaRoot{
			Path: "/project/" + projectName + "/groups/" + name, Scope: AreaScopeGroup, ScopeRef: id,
			Writable: writable, OwnerKind: AreaOwnerProject, OwnerID: p.ID,
		})
	}
	sortRootsByPath(out)
	return out, nil
}

// membershipProjectRoots lists, for every live project of the user, the
// project root and the roots of its groups.
func (s *Service) membershipProjectRoots(ctx context.Context, userID string) ([]AreaRoot, error) {
	projects, names, err := s.projectRootNames(ctx, userID)
	if err != nil {
		return nil, err
	}
	var roots []AreaRoot
	for _, p := range projects {
		role, err := s.fileProjects.FileProjectRole(ctx, p.ID, userID)
		if err != nil {
			return nil, err
		}
		if role == "" {
			continue // removed since the list was read
		}
		writable := canWriteProject(role)
		roots = append(roots, projectRoot(names[p.ID], p, writable))
		groupRoots, err := s.projectGroupRoots(ctx, names[p.ID], p, writable, nil)
		if err != nil {
			return nil, err
		}
		roots = append(roots, groupRoots...)
	}
	return roots, nil
}

// ChatAreaRoots lists the roots a chat sees for userID. A personal chat: /me,
// /me/groups/<name> for each group of the chat (named by groupRootNames, sorted
// by path), and /chat. A project chat the user may see: /me (the user's own,
// never another member's), /project/<name>, /project/<name>/chat (this chat's
// area) and /project/<name>/groups/<group> for each project group that holds
// the chat; the project roots are writable for a writer or the owner and
// read-only for a reader. AreaID is filled for the roots whose area already
// exists.
func (s *Service) ChatAreaRoots(ctx context.Context, userID, chatID string) ([]AreaRoot, error) {
	if err := s.RequireFilesModule(ctx); err != nil {
		return nil, err
	}
	if s.fileAreas == nil {
		return nil, ErrFilesModuleDisabled
	}
	if s.chats == nil || chatID == "" {
		return nil, ErrFilesNotFound
	}
	row, err := s.chats.ChatMetaByID(ctx, chatID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil, ErrFilesNotFound
	}
	if err != nil {
		return nil, err
	}
	roots := []AreaRoot{{Path: "/me", Scope: AreaScopeAll, Writable: true}}
	var more []AreaRoot
	if row.ProjectID != "" {
		more, err = s.projectChatRoots(ctx, userID, chatID, row)
	} else {
		more, err = s.personalChatRoots(ctx, userID, chatID, row)
	}
	if err != nil {
		return nil, err
	}
	roots = append(roots, more...)
	if err := s.fillRootAreaIDs(ctx, userID, roots); err != nil {
		return nil, err
	}
	return roots, nil
}

// personalChatRoots lists the roots of a personal chat after /me for its
// owner userID: the chat's groups, then /chat.
func (s *Service) personalChatRoots(ctx context.Context, userID, chatID string, row store.ChatMeta) ([]AreaRoot, error) {
	if row.UserID != userID {
		return nil, ErrFilesNotFound
	}
	var roots []AreaRoot
	if s.chatGroups != nil {
		groupRoots, err := s.chatGroupRoots(ctx, userID, chatID)
		if err != nil {
			return nil, err
		}
		roots = append(roots, groupRoots...)
	}
	return append(roots, AreaRoot{Path: "/chat", Scope: AreaScopeChat, ScopeRef: chatID, Writable: true}), nil
}

// projectChatRoots lists the project roots of a project chat for userID.
func (s *Service) projectChatRoots(ctx context.Context, userID, chatID string, row store.ChatMeta) ([]AreaRoot, error) {
	p, role, err := s.projectRole(ctx, userID, row.ProjectID)
	if err != nil {
		return nil, err
	}
	if err := s.checkProjectChat(ctx, userID, p.ID, chatID, ErrFilesNotFound); err != nil {
		return nil, err
	}
	_, names, err := s.projectRootNames(ctx, userID)
	if err != nil {
		return nil, err
	}
	name, ok := names[p.ID]
	if !ok {
		return nil, ErrFilesNotFound
	}
	writable := canWriteProject(role)
	chatRoot := projectRoot(name, p, writable)
	chatRoot.Path, chatRoot.Scope, chatRoot.ScopeRef = chatRoot.Path+"/chat", AreaScopeChat, chatID
	roots := []AreaRoot{projectRoot(name, p, writable), chatRoot}
	if s.chatGroups == nil {
		return roots, nil
	}
	held, err := s.chatGroups.ChatGroupsOfChat(ctx, chatID)
	if err != nil {
		return nil, err
	}
	heldSet := make(map[string]bool, len(held))
	for _, id := range held {
		heldSet[id] = true
	}
	groupRoots, err := s.projectGroupRoots(ctx, name, p, writable, func(id string) bool { return heldSet[id] })
	if err != nil {
		return nil, err
	}
	return append(roots, groupRoots...), nil
}

// chatGroupRoots lists the /me/groups/<name> roots of the chat's groups,
// named by groupRootNames and sorted by path.
func (s *Service) chatGroupRoots(ctx context.Context, userID, chatID string) ([]AreaRoot, error) {
	ids, err := s.chatGroups.ChatGroupsOfChat(ctx, chatID)
	if err != nil {
		return nil, err
	}
	names, err := s.groupRootNames(ctx, AreaOwnerUser, userID)
	if err != nil {
		return nil, err
	}
	var groupRoots []AreaRoot
	for _, id := range ids {
		if name, ok := names[id]; ok {
			groupRoots = append(groupRoots, AreaRoot{Path: "/me/groups/" + name, Scope: AreaScopeGroup, ScopeRef: id, Writable: true})
		}
	}
	sortRootsByPath(groupRoots)
	return groupRoots, nil
}

// fillRootAreaIDs sets the AreaID of every root whose live area already
// exists: the user's own for a root without an owner, the project's otherwise.
func (s *Service) fillRootAreaIDs(ctx context.Context, userID string, roots []AreaRoot) error {
	for i := range roots {
		ownerKind, ownerID := AreaOwnerUser, userID
		if roots[i].OwnerKind != "" {
			ownerKind, ownerID = roots[i].OwnerKind, roots[i].OwnerID
		}
		a, err := s.fileAreas.LiveFileAreaFor(ctx, ownerKind, ownerID, roots[i].Scope, roots[i].ScopeRef)
		if err == nil {
			roots[i].AreaID = a.ID
		} else if !errors.Is(err, storeerr.ErrNotFound) {
			return err
		}
	}
	return nil
}
