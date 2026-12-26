// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ChatGroupStore is the part of the chat-group store the portal service needs.
type ChatGroupStore interface {
	CreateChatGroup(ctx context.Context, g store.ChatGroup) error
	RenameChatGroup(ctx context.Context, id, name string, at time.Time) error
	DeleteChatGroup(ctx context.Context, id string) error
	ChatGroupByID(ctx context.Context, id string) (store.ChatGroup, error)
	ChatGroupsByOwner(ctx context.Context, ownerKind, ownerID string) ([]store.ChatGroup, error)
	SetChatGroupMembers(ctx context.Context, groupID string, chatIDs []string) error
	ChatGroupMembers(ctx context.Context, groupID string) ([]string, error)
	ChatGroupsOfChat(ctx context.Context, chatID string) ([]string, error)
}

// maxChatGroupNameRunes is the longest group name.
const maxChatGroupNameRunes = 80

// ChatGroupDTO is a chat group with its member chats.
type ChatGroupDTO struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	ChatIDs []string `json:"chat_ids"`
}

// cleanChatGroupName trims name and checks 1-80 runes without control characters.
func cleanChatGroupName(name string) (string, error) {
	name = strings.TrimSpace(name)
	n := utf8.RuneCountInString(name)
	if n < 1 || n > maxChatGroupNameRunes || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", ErrChatGroupNameInvalid
	}
	return name, nil
}

// manageableChatGroup loads a group userID may change: one the user owns, or a
// group of a project the user writes in. Any other group, a project group of a
// non-member included, is not found; a project reader is forbidden.
func (s *Service) manageableChatGroup(ctx context.Context, userID, groupID string) (store.ChatGroup, error) {
	if s.chatGroups == nil {
		return store.ChatGroup{}, ErrChatGroupNotFound
	}
	g, err := s.chatGroups.ChatGroupByID(ctx, groupID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return store.ChatGroup{}, ErrChatGroupNotFound
	}
	if err != nil {
		return store.ChatGroup{}, err
	}
	if err := s.checkGroupOwner(ctx, userID, g.OwnerKind, g.OwnerID, true); err != nil {
		return store.ChatGroup{}, err
	}
	return g, nil
}

// checkGroupOwner proves that userID may act on the groups of the owner: the
// user themself, or a member of the project (a writer or the owner when write;
// a reader then gets ErrPrincipalForbidden).
func (s *Service) checkGroupOwner(ctx context.Context, userID, ownerKind, ownerID string, write bool) error {
	switch ownerKind {
	case AreaOwnerUser:
		if ownerID != userID {
			return ErrChatGroupNotFound
		}
		return nil
	case AreaOwnerProject:
		_, role, err := s.projectRole(ctx, userID, ownerID)
		if errors.Is(err, ErrFilesNotFound) {
			return ErrChatGroupNotFound
		}
		if err != nil {
			return err
		}
		if write && !canWriteProject(role) {
			// A reader's refusal, the same as for a project chat write:
			// writers may manage groups, so it is not the owner-only
			// file_projects.forbidden.
			return ErrPrincipalForbidden
		}
		return nil
	}
	return ErrChatGroupNotFound
}

// Every method below starts with areasReady, the gate EnsureArea uses, so a group
// is only ever touched where its area can later be created: the files module is on,
// a capture key exists and the store is not volatile.

// CreateChatGroup creates an empty group of the owner ownerKind/ownerID: the
// user themself, or a project the user writes in. Names are unique per owner.
func (s *Service) CreateChatGroup(ctx context.Context, userID, ownerKind, ownerID, name string) (ChatGroupDTO, error) {
	if err := s.areasReady(ctx); err != nil {
		return ChatGroupDTO{}, err
	}
	if err := s.checkGroupOwner(ctx, userID, ownerKind, ownerID, true); err != nil {
		return ChatGroupDTO{}, err
	}
	name, err := cleanChatGroupName(name)
	if err != nil {
		return ChatGroupDTO{}, err
	}
	if s.chatGroups == nil {
		return ChatGroupDTO{}, ErrChatGroupNotFound
	}
	idHex, err := compactRandomHexWithError(16)
	if err != nil {
		return ChatGroupDTO{}, err
	}
	now := s.clock().UTC()
	g := store.ChatGroup{ID: "cgr_" + idHex, OwnerKind: ownerKind, OwnerID: ownerID, Name: name, CreatedAt: now, UpdatedAt: now}
	if err := s.chatGroups.CreateChatGroup(ctx, g); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return ChatGroupDTO{}, ErrChatGroupNameTaken
		}
		return ChatGroupDTO{}, err
	}
	return ChatGroupDTO{ID: g.ID, Name: g.Name, ChatIDs: []string{}}, nil
}

// RenameChatGroup renames one of the user's groups.
func (s *Service) RenameChatGroup(ctx context.Context, userID, groupID, name string) (ChatGroupDTO, error) {
	if err := s.areasReady(ctx); err != nil {
		return ChatGroupDTO{}, err
	}
	name, err := cleanChatGroupName(name)
	if err != nil {
		return ChatGroupDTO{}, err
	}
	g, err := s.manageableChatGroup(ctx, userID, groupID)
	if err != nil {
		return ChatGroupDTO{}, err
	}
	if err := s.chatGroups.RenameChatGroup(ctx, g.ID, name, s.clock().UTC()); err != nil {
		switch {
		case errors.Is(err, store.ErrConflict):
			return ChatGroupDTO{}, ErrChatGroupNameTaken
		case errors.Is(err, storeerr.ErrNotFound):
			return ChatGroupDTO{}, ErrChatGroupNotFound
		}
		return ChatGroupDTO{}, err
	}
	members, err := s.visibleGroupMembers(ctx, userID, g)
	if err != nil {
		return ChatGroupDTO{}, err
	}
	return ChatGroupDTO{ID: g.ID, Name: name, ChatIDs: members}, nil
}

// DeleteChatGroup deletes a group and soft-deletes its area. The group goes first:
// a failed area delete leaves an orphan the sweep catches.
func (s *Service) DeleteChatGroup(ctx context.Context, userID, groupID string) error {
	if err := s.areasReady(ctx); err != nil {
		return err
	}
	g, err := s.manageableChatGroup(ctx, userID, groupID)
	if err != nil {
		return err
	}
	if err := s.chatGroups.DeleteChatGroup(ctx, g.ID); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrChatGroupNotFound
		}
		return err
	}
	if s.fileAreas == nil {
		return nil
	}
	area, err := s.fileAreas.LiveFileAreaFor(ctx, g.OwnerKind, g.OwnerID, AreaScopeGroup, g.ID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.fileAreas.SoftDeleteFileArea(ctx, area.ID, s.clock().UTC()); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
		return err
	}
	return nil
}

// ListChatGroups lists the user's groups with their chats, by name.
func (s *Service) ListChatGroups(ctx context.Context, userID string) ([]ChatGroupDTO, error) {
	if err := s.areasReady(ctx); err != nil {
		return nil, err
	}
	if s.chatGroups == nil {
		return []ChatGroupDTO{}, nil
	}
	groups, err := s.chatGroups.ChatGroupsByOwner(ctx, AreaOwnerUser, userID)
	if err != nil {
		return nil, err
	}
	out := make([]ChatGroupDTO, 0, len(groups))
	for _, g := range groups {
		members, err := s.chatGroups.ChatGroupMembers(ctx, g.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, ChatGroupDTO{ID: g.ID, Name: g.Name, ChatIDs: members})
	}
	return out, nil
}

// ListProjectChatGroups lists a project's groups with the chats the user may
// see, by name; any member may list them.
func (s *Service) ListProjectChatGroups(ctx context.Context, userID, projectID string) ([]ChatGroupDTO, error) {
	if err := s.areasReady(ctx); err != nil {
		return nil, err
	}
	if s.chatGroups == nil {
		return []ChatGroupDTO{}, nil
	}
	if err := s.checkGroupOwner(ctx, userID, AreaOwnerProject, projectID, false); err != nil {
		return nil, err
	}
	groups, err := s.chatGroups.ChatGroupsByOwner(ctx, AreaOwnerProject, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]ChatGroupDTO, 0, len(groups))
	for _, g := range groups {
		members, err := s.visibleGroupMembers(ctx, userID, g)
		if err != nil {
			return nil, err
		}
		out = append(out, ChatGroupDTO{ID: g.ID, Name: g.Name, ChatIDs: members})
	}
	return out, nil
}

// SetChatGroupChats replaces a group's chats. Every chat must be the user's own
// (a personal group) or a chat of the project the user may see (a project
// group). On a project group the chats the user cannot see, another member's
// private ones, stay where they are.
func (s *Service) SetChatGroupChats(ctx context.Context, userID, groupID string, chatIDs []string) error {
	if err := s.areasReady(ctx); err != nil {
		return err
	}
	g, err := s.manageableChatGroup(ctx, userID, groupID)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(chatIDs))
	unique := make([]string, 0, len(chatIDs))
	for _, id := range chatIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if err := s.checkGroupChat(ctx, userID, g, id, ErrChatGroupChatNotFound); err != nil {
			return err
		}
		unique = append(unique, id)
	}
	if g.OwnerKind == AreaOwnerProject {
		kept, err := s.unseenGroupMembers(ctx, userID, g, seen)
		if err != nil {
			return err
		}
		unique = append(unique, kept...)
	}
	if err := s.chatGroups.SetChatGroupMembers(ctx, g.ID, unique); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrChatGroupChatNotFound
		}
		return err
	}
	return nil
}

// visibleGroupMembers lists the chats of group g that userID may see: all of a
// personal group's, and of a project group's the shared ones and the user's own.
func (s *Service) visibleGroupMembers(ctx context.Context, userID string, g store.ChatGroup) ([]string, error) {
	members, err := s.chatGroups.ChatGroupMembers(ctx, g.ID)
	if err != nil || g.OwnerKind != AreaOwnerProject {
		return members, err
	}
	visible := make([]string, 0, len(members))
	for _, id := range members {
		err := s.checkProjectChat(ctx, userID, g.OwnerID, id, ErrChatGroupChatNotFound)
		if errors.Is(err, ErrChatGroupChatNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		visible = append(visible, id)
	}
	return visible, nil
}

// checkGroupChat is notFound unless chatID may be held by group g for userID.
func (s *Service) checkGroupChat(ctx context.Context, userID string, g store.ChatGroup, chatID string, notFound error) error {
	if g.OwnerKind == AreaOwnerProject {
		return s.checkProjectChat(ctx, userID, g.OwnerID, chatID, notFound)
	}
	return s.checkChatOwned(ctx, userID, chatID, notFound)
}

// unseenGroupMembers lists the chats of project group g that userID cannot see
// and that are not in skip.
func (s *Service) unseenGroupMembers(ctx context.Context, userID string, g store.ChatGroup, skip map[string]struct{}) ([]string, error) {
	members, err := s.chatGroups.ChatGroupMembers(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	var kept []string
	for _, id := range members {
		if _, ok := skip[id]; ok {
			continue
		}
		err := s.checkProjectChat(ctx, userID, g.OwnerID, id, ErrChatGroupChatNotFound)
		if errors.Is(err, ErrChatGroupChatNotFound) {
			kept = append(kept, id)
			continue
		}
		if err != nil {
			return nil, err
		}
	}
	return kept, nil
}
