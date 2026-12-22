// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"sort"
	"sync"
	"time"
)

// MemoryChatGroupStore is the volatile twin of the chat_groups tables. It
// enforces by hand what the schema enforces: a unique name per owner, member
// chats that exist, and the cascades -- deleting a group drops its members, and
// a chat leaving the MemoryChatStore (deleted or evicted) leaves every group.
type MemoryChatGroupStore struct {
	mu      sync.Mutex
	chats   *MemoryChatStore
	groups  map[string]ChatGroup
	members map[string]map[string]struct{} // group id -> chat ids
}

// NewMemoryChatGroupStore returns an empty store that checks members against,
// and follows the deletions of, chats.
func NewMemoryChatGroupStore(chats *MemoryChatStore) *MemoryChatGroupStore {
	g := &MemoryChatGroupStore{chats: chats, groups: map[string]ChatGroup{}, members: map[string]map[string]struct{}{}}
	chats.mu.Lock()
	chats.onDrop = append(chats.onDrop, g.dropChat)
	chats.mu.Unlock()
	return g
}

// dropChat runs under the chat store's lock, so it must not touch the chat store.
func (g *MemoryChatGroupStore) dropChat(chatID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, set := range g.members {
		delete(set, chatID)
	}
}

func (g *MemoryChatGroupStore) nameTaken(ownerKind, ownerID, name, except string) bool {
	for _, other := range g.groups {
		if other.ID != except && other.OwnerKind == ownerKind && other.OwnerID == ownerID && other.Name == name {
			return true
		}
	}
	return false
}

func (g *MemoryChatGroupStore) CreateChatGroup(_ context.Context, group ChatGroup) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, taken := g.groups[group.ID]; taken || g.nameTaken(group.OwnerKind, group.OwnerID, group.Name, "") {
		return ErrConflict
	}
	g.groups[group.ID] = group
	g.members[group.ID] = map[string]struct{}{}
	return nil
}

func (g *MemoryChatGroupStore) RenameChatGroup(_ context.Context, id, name string, at time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	group, ok := g.groups[id]
	if !ok {
		return ErrNotFound
	}
	if g.nameTaken(group.OwnerKind, group.OwnerID, name, id) {
		return ErrConflict
	}
	group.Name, group.UpdatedAt = name, at
	g.groups[id] = group
	return nil
}

func (g *MemoryChatGroupStore) DeleteChatGroup(_ context.Context, id string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.groups[id]; !ok {
		return ErrNotFound
	}
	delete(g.groups, id)
	delete(g.members, id)
	return nil
}

func (g *MemoryChatGroupStore) ChatGroupByID(_ context.Context, id string) (ChatGroup, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	group, ok := g.groups[id]
	if !ok {
		return ChatGroup{}, ErrNotFound
	}
	return group, nil
}

func (g *MemoryChatGroupStore) ChatGroupsByOwner(_ context.Context, ownerKind, ownerID string) ([]ChatGroup, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := []ChatGroup{}
	for _, group := range g.groups {
		if group.OwnerKind == ownerKind && group.OwnerID == ownerID {
			out = append(out, group)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// SetChatGroupMembers replaces the member set. Group and chats are validated
// before anything changes, like the SQL transaction's rollback.
func (g *MemoryChatGroupStore) SetChatGroupMembers(ctx context.Context, groupID string, chatIDs []string) error {
	// Chat existence is checked before taking g.mu: the chat store calls into
	// this store while holding its own lock, so the order must never invert.
	for _, id := range chatIDs {
		if _, err := g.chats.ChatByID(ctx, id); err != nil {
			return err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.groups[groupID]; !ok {
		return ErrNotFound
	}
	set := make(map[string]struct{}, len(chatIDs))
	for _, id := range chatIDs {
		set[id] = struct{}{}
	}
	g.members[groupID] = set
	return nil
}

func (g *MemoryChatGroupStore) ChatGroupMembers(_ context.Context, groupID string) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	set, ok := g.members[groupID]
	if !ok {
		return nil, ErrNotFound
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

func (g *MemoryChatGroupStore) ChatGroupsOfChat(_ context.Context, chatID string) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := []string{}
	for id, set := range g.members {
		if _, ok := set[chatID]; ok {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}
