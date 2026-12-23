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

// ownedChatGroup loads a group the user owns; any other group is not found.
func (s *Service) ownedChatGroup(ctx context.Context, userID, groupID string) (store.ChatGroup, error) {
	if s.chatGroups == nil {
		return store.ChatGroup{}, ErrChatGroupNotFound
	}
	g, err := s.chatGroups.ChatGroupByID(ctx, groupID)
	if errors.Is(err, storeerr.ErrNotFound) || (err == nil && (g.OwnerKind != AreaOwnerUser || g.OwnerID != userID)) {
		return store.ChatGroup{}, ErrChatGroupNotFound
	}
	return g, err
}

// Every method below starts with areasReady, the gate EnsureUserArea uses, so a group
// is only ever touched where its area can later be created: the files module is on,
// a capture key exists and the store is not volatile.

// CreateChatGroup creates an empty group; names are unique per user.
func (s *Service) CreateChatGroup(ctx context.Context, userID, name string) (ChatGroupDTO, error) {
	if err := s.areasReady(ctx); err != nil {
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
	g := store.ChatGroup{ID: "cgr_" + idHex, OwnerKind: AreaOwnerUser, OwnerID: userID, Name: name, CreatedAt: now, UpdatedAt: now}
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
	g, err := s.ownedChatGroup(ctx, userID, groupID)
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
	members, err := s.chatGroups.ChatGroupMembers(ctx, g.ID)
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
	g, err := s.ownedChatGroup(ctx, userID, groupID)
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
	area, err := s.fileAreas.LiveFileAreaFor(ctx, AreaOwnerUser, userID, AreaScopeGroup, g.ID)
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

// SetChatGroupChats replaces a group's chats; every chat must be the user's.
func (s *Service) SetChatGroupChats(ctx context.Context, userID, groupID string, chatIDs []string) error {
	if err := s.areasReady(ctx); err != nil {
		return err
	}
	g, err := s.ownedChatGroup(ctx, userID, groupID)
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
		if err := s.checkChatOwned(ctx, userID, id, ErrChatGroupChatNotFound); err != nil {
			return err
		}
		unique = append(unique, id)
	}
	if err := s.chatGroups.SetChatGroupMembers(ctx, g.ID, unique); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrChatGroupChatNotFound
		}
		return err
	}
	return nil
}
