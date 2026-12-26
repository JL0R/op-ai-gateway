// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"sort"
	"sync"
	"time"
)

// MemoryFileProjectStore is the volatile twin of the file-project tables, for
// the memory driver. It enforces by hand what the schema enforces: a unique id,
// one invite per project and address, a unique token hash, and the cascades --
// deleting a project drops its members, invites and (when a chat store is
// given) its chats. It does not check the user references (there is no user
// table here).
type MemoryFileProjectStore struct {
	mu       sync.Mutex
	chats    *MemoryChatStore
	projects map[string]FileProject
	members  map[string]map[string]FileProjectMember // project id -> user id
	invites  map[string]FileProjectInvite            // invite id
}

// NewMemoryFileProjectStore returns an empty store; chats, when not nil, loses
// the chats of a deleted project.
func NewMemoryFileProjectStore(chats *MemoryChatStore) *MemoryFileProjectStore {
	return &MemoryFileProjectStore{
		chats:    chats,
		projects: map[string]FileProject{},
		members:  map[string]map[string]FileProjectMember{},
		invites:  map[string]FileProjectInvite{},
	}
}

func copyFileProject(p FileProject) FileProject {
	p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
	p.DeletedAt = copyTimePtr(p.DeletedAt)
	return p
}

func utcMember(m FileProjectMember) FileProjectMember {
	m.JoinedAt = m.JoinedAt.UTC()
	return m
}

func (m *MemoryFileProjectStore) CreateFileProject(_ context.Context, p FileProject, owner FileProjectMember) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, taken := m.projects[p.ID]; taken {
		return ErrConflict
	}
	owner.ProjectID = p.ID
	m.projects[p.ID] = copyFileProject(p)
	m.members[p.ID] = map[string]FileProjectMember{owner.UserID: utcMember(owner)}
	return nil
}

func (m *MemoryFileProjectStore) FileProjectByID(_ context.Context, id string) (FileProject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.projects[id]
	if !ok {
		return FileProject{}, ErrNotFound
	}
	return copyFileProject(p), nil
}

func (m *MemoryFileProjectStore) FileProjectsOfUser(_ context.Context, userID string) ([]FileProject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []FileProject{}
	for id, p := range m.projects {
		if _, member := m.members[id][userID]; member && p.DeletedAt == nil {
			out = append(out, copyFileProject(p))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].ID < out[j].ID
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (m *MemoryFileProjectStore) FileProjectsDeletedBefore(_ context.Context, before time.Time) ([]FileProject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []FileProject{}
	for _, p := range m.projects {
		if p.DeletedAt != nil && p.DeletedAt.Before(before) {
			out = append(out, copyFileProject(p))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].DeletedAt.Equal(*out[j].DeletedAt) {
			return out[i].DeletedAt.Before(*out[j].DeletedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *MemoryFileProjectStore) mutate(id string, fn func(*FileProject)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.projects[id]
	if !ok {
		return ErrNotFound
	}
	fn(&p)
	m.projects[id] = p
	return nil
}

func (m *MemoryFileProjectStore) RenameFileProject(_ context.Context, id, name string, at time.Time) error {
	return m.mutate(id, func(p *FileProject) { p.Name, p.UpdatedAt = name, at.UTC() })
}

func (m *MemoryFileProjectStore) SetFileProjectStorageServer(_ context.Context, id, serverID string, at time.Time) error {
	return m.mutate(id, func(p *FileProject) { p.StorageServerID, p.UpdatedAt = serverID, at.UTC() })
}

func (m *MemoryFileProjectStore) SoftDeleteFileProject(_ context.Context, id string, at time.Time) error {
	return m.mutate(id, func(p *FileProject) {
		if p.DeletedAt == nil {
			p.DeletedAt = copyTimePtr(&at)
		}
		p.UpdatedAt = at.UTC()
	})
}

func (m *MemoryFileProjectStore) DeleteFileProject(_ context.Context, id string) error {
	m.mu.Lock()
	if _, ok := m.projects[id]; !ok {
		m.mu.Unlock()
		return ErrNotFound
	}
	delete(m.projects, id)
	delete(m.members, id)
	for invID, inv := range m.invites {
		if inv.ProjectID == id {
			delete(m.invites, invID)
		}
	}
	m.mu.Unlock()
	if m.chats != nil {
		m.chats.dropProjectChats(id)
	}
	return nil
}

func (m *MemoryFileProjectStore) SetFileProjectMember(_ context.Context, member FileProjectMember) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	set, ok := m.members[member.ProjectID]
	if !ok {
		return ErrNotFound
	}
	if existing, held := set[member.UserID]; held {
		existing.Role = member.Role
		set[member.UserID] = existing
		return nil
	}
	set[member.UserID] = utcMember(member)
	return nil
}

func (m *MemoryFileProjectStore) RemoveFileProjectMember(_ context.Context, projectID, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.members[projectID][userID]; !ok {
		return ErrNotFound
	}
	delete(m.members[projectID], userID)
	return nil
}

func (m *MemoryFileProjectStore) FileProjectMembers(_ context.Context, projectID string) ([]FileProjectMember, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []FileProjectMember{}
	for _, member := range m.members[projectID] {
		out = append(out, member)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].JoinedAt.Equal(out[j].JoinedAt) {
			return out[i].UserID < out[j].UserID
		}
		return out[i].JoinedAt.Before(out[j].JoinedAt)
	})
	return out, nil
}

func (m *MemoryFileProjectStore) FileProjectRole(_ context.Context, projectID, userID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.members[projectID][userID].Role, nil
}

func (m *MemoryFileProjectStore) SetFileProjectOwner(_ context.Context, projectID, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.projects[projectID]
	if !ok {
		return ErrNotFound
	}
	set := m.members[projectID]
	next, ok := set[userID]
	if !ok {
		return ErrNotFound
	}
	if prev, held := set[p.OwnerUserID]; held && p.OwnerUserID != userID {
		prev.Role = "writer"
		set[p.OwnerUserID] = prev
	}
	next.Role = "owner"
	set[userID] = next
	p.OwnerUserID, p.UpdatedAt = userID, time.Now().UTC()
	m.projects[projectID] = p
	return nil
}

func (m *MemoryFileProjectStore) UpsertFileProjectInvite(_ context.Context, inv FileProjectInvite) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.projects[inv.ProjectID]; !ok {
		return ErrNotFound
	}
	inv.CreatedAt, inv.ExpiresAt = inv.CreatedAt.UTC(), inv.ExpiresAt.UTC()
	existingID := ""
	for id, other := range m.invites {
		if other.ProjectID == inv.ProjectID && other.EmailNorm == inv.EmailNorm {
			existingID = id
		} else if other.TokenSHA256 == inv.TokenSHA256 {
			return ErrConflict
		}
	}
	if existingID != "" {
		inv.ID = existingID
	} else if _, taken := m.invites[inv.ID]; taken {
		return ErrConflict
	}
	m.invites[inv.ID] = inv
	return nil
}

func (m *MemoryFileProjectStore) FileProjectInvites(_ context.Context, projectID string) ([]FileProjectInvite, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []FileProjectInvite{}
	for _, inv := range m.invites {
		if inv.ProjectID == projectID {
			out = append(out, inv)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (m *MemoryFileProjectStore) FileProjectInviteByTokenHash(_ context.Context, tokenSHA256 string) (FileProjectInvite, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, inv := range m.invites {
		if inv.TokenSHA256 == tokenSHA256 {
			return inv, nil
		}
	}
	return FileProjectInvite{}, ErrNotFound
}

func (m *MemoryFileProjectStore) DeleteFileProjectInvite(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.invites[id]; !ok {
		return ErrNotFound
	}
	delete(m.invites, id)
	return nil
}
