// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"op-ai-gateway/internal/storeerr"
	"sort"
)

// --- AgentStore and VaultStore: templates, sessions, run tokens, vault
// (migrations 154-156) ---

func copyAgentTemplate(t AgentTemplate) AgentTemplate {
	t.OwnerUserID = copyStringPtr(t.OwnerUserID)
	t.RepoHosts = normalizeStrings(t.RepoHosts)
	t.CreatedAt, t.UpdatedAt = t.CreatedAt.UTC(), t.UpdatedAt.UTC()
	return t
}

func copyAgentSession(a AgentSession) AgentSession {
	a.StartedAt, a.EndedAt = utcTimePtr(a.StartedAt), utcTimePtr(a.EndedAt)
	a.VaultEntryIDs = normalizeStrings(a.VaultEntryIDs)
	a.CreatedAt, a.LastActivityAt = a.CreatedAt.UTC(), a.LastActivityAt.UTC()
	return a
}

func copyVaultEntry(e VaultEntry) VaultEntry {
	e.OwnerUserID = copyStringPtr(e.OwnerUserID)
	e.CreatedAt, e.UpdatedAt = e.CreatedAt.UTC(), e.UpdatedAt.UTC()
	return e
}

// sortedKeys returns the keys of a set, sorted; never nil.
func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// setOf returns a set of ids, collapsing duplicates.
func setOf(ids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// idsInGroups returns the sorted union of the sets of the named groups.
func idsInGroups(links map[string]map[string]struct{}, rgIDs []string) []string {
	union := map[string]struct{}{}
	for _, rg := range rgIDs {
		for id := range links[rg] {
			union[id] = struct{}{}
		}
	}
	return sortedKeys(union)
}

// setGroupLinks makes rgIDs the whole group set of id in links (rg -> ids);
// an unknown group is ErrNotFound and leaves the links untouched. Callers hold
// m.mu for writing.
func (m *MemoryStore) setGroupLinks(links map[string]map[string]struct{}, id string, rgIDs []string) error {
	for _, rg := range rgIDs {
		if _, ok := m.resourceGroups[rg]; !ok {
			return storeerr.ErrNotFound
		}
	}
	for _, set := range links {
		delete(set, id)
	}
	for _, rg := range rgIDs {
		if links[rg] == nil {
			links[rg] = map[string]struct{}{}
		}
		links[rg][id] = struct{}{}
	}
	return nil
}

// CreateAgentTemplate mirrors the SQL insert and its foreign key and unique
// constraints.
func (m *MemoryStore) CreateAgentTemplate(_ context.Context, t AgentTemplate) (AgentTemplate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agentTemplates[t.ID]; ok {
		return AgentTemplate{}, storeerr.ErrConflict
	}
	if _, ok := m.workloadContainers[t.ContainerID]; !ok {
		return AgentTemplate{}, storeerr.ErrNotFound
	}
	for _, other := range m.agentTemplates {
		if other.Slug == t.Slug {
			return AgentTemplate{}, ErrSlugTaken
		}
		if other.ContainerID == t.ContainerID {
			return AgentTemplate{}, storeerr.ErrConflict
		}
	}
	m.agentTemplates[t.ID] = copyAgentTemplate(t)
	return copyAgentTemplate(t), nil
}

// UpdateAgentTemplate keeps id, slug, container_id and created_at, like the SQL
// update.
func (m *MemoryStore) UpdateAgentTemplate(_ context.Context, t AgentTemplate) (AgentTemplate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.agentTemplates[t.ID]
	if !ok {
		return AgentTemplate{}, storeerr.ErrNotFound
	}
	t.Slug, t.ContainerID, t.CreatedAt = cur.Slug, cur.ContainerID, cur.CreatedAt
	m.agentTemplates[t.ID] = copyAgentTemplate(t)
	return copyAgentTemplate(t), nil
}

// DeleteAgentTemplate cascades to the sessions, run tokens, links and grants.
func (m *MemoryStore) DeleteAgentTemplate(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agentTemplates[id]; !ok {
		return storeerr.ErrNotFound
	}
	m.deleteAgentTemplateLocked(id)
	return nil
}

// deleteAgentTemplateLocked drops the template and what cascades from it.
// Callers must hold m.mu for writing.
func (m *MemoryStore) deleteAgentTemplateLocked(id string) {
	delete(m.agentTemplates, id)
	for sid, sess := range m.agentSessions {
		if sess.TemplateID == id {
			delete(m.agentSessions, sid)
			delete(m.agentRunTokens, sid)
		}
	}
	for _, set := range m.resourceGroupAgents {
		delete(set, id)
	}
	for _, set := range m.tokenAgents {
		delete(set, id)
	}
	for _, set := range m.vaultEntryAgents {
		delete(set, id)
	}
}

func (m *MemoryStore) AgentTemplateByID(_ context.Context, id string) (AgentTemplate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.agentTemplates[id]
	if !ok {
		return AgentTemplate{}, storeerr.ErrNotFound
	}
	return copyAgentTemplate(t), nil
}

func (m *MemoryStore) AgentTemplateBySlug(_ context.Context, slug string) (AgentTemplate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, t := range m.agentTemplates {
		if t.Slug == slug {
			return copyAgentTemplate(t), nil
		}
	}
	return AgentTemplate{}, storeerr.ErrNotFound
}

func (m *MemoryStore) AgentTemplates(_ context.Context) ([]AgentTemplate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AgentTemplate, 0, len(m.agentTemplates))
	for _, t := range m.agentTemplates {
		out = append(out, copyAgentTemplate(t))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *MemoryStore) SetAgentTemplateResourceGroups(_ context.Context, id string, rgIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agentTemplates[id]; !ok {
		return storeerr.ErrNotFound
	}
	return m.setGroupLinks(m.resourceGroupAgents, id, rgIDs)
}

func (m *MemoryStore) AgentTemplateIDsInResourceGroups(_ context.Context, rgIDs []string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return idsInGroups(m.resourceGroupAgents, rgIDs), nil
}

// CreateAgentSession mirrors the SQL insert: a duplicate id is ErrConflict, an
// unknown template ErrNotFound (the chat, user and token foreign keys have no
// memory counterpart).
func (m *MemoryStore) CreateAgentSession(_ context.Context, a AgentSession) (AgentSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agentSessions[a.ID]; ok {
		return AgentSession{}, storeerr.ErrConflict
	}
	if _, ok := m.agentTemplates[a.TemplateID]; !ok {
		return AgentSession{}, storeerr.ErrNotFound
	}
	m.agentSessions[a.ID] = copyAgentSession(a)
	return copyAgentSession(a), nil
}

// UpdateAgentSession writes the same columns as the SQL update.
func (m *MemoryStore) UpdateAgentSession(_ context.Context, a AgentSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.agentSessions[a.ID]
	if !ok {
		return storeerr.ErrNotFound
	}
	cur.RepoURL, cur.RepoRef, cur.ACPSessionID, cur.InstanceKey = a.RepoURL, a.RepoRef, a.ACPSessionID, a.InstanceKey
	cur.State, cur.EndReason, cur.StartedAt, cur.EndedAt = a.State, a.EndReason, a.StartedAt, a.EndedAt
	cur.LastActivityAt, cur.VaultEntryIDs = a.LastActivityAt, a.VaultEntryIDs
	cur.ResumedFrom, cur.ResumeMode, cur.WorktreeKey = a.ResumedFrom, a.ResumeMode, a.WorktreeKey
	cur.StateDir, cur.StateClean = a.StateDir, a.StateClean
	m.agentSessions[a.ID] = copyAgentSession(cur)
	return nil
}

func (m *MemoryStore) AgentSessionByID(_ context.Context, id string) (AgentSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.agentSessions[id]
	if !ok {
		return AgentSession{}, storeerr.ErrNotFound
	}
	return copyAgentSession(a), nil
}

// agentSessionsWhere lists the sessions matching keep, ordered by creation time
// (newest first when desc), then id. Callers hold m.mu.
func (m *MemoryStore) agentSessionsWhere(keep func(AgentSession) bool, desc bool) []AgentSession {
	out := make([]AgentSession, 0)
	for _, a := range m.agentSessions {
		if keep(a) {
			out = append(out, copyAgentSession(a))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt) != desc
		}
		return (out[i].ID < out[j].ID) != desc
	})
	return out
}

func (m *MemoryStore) AgentSessionsByUser(_ context.Context, userID string) ([]AgentSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.agentSessionsWhere(func(a AgentSession) bool { return a.UserID == userID }, true), nil
}

func (m *MemoryStore) AgentSessionsByParentToken(_ context.Context, tokenID, templateID string) ([]AgentSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.agentSessionsWhere(func(a AgentSession) bool {
		return a.ParentTokenID == tokenID && (templateID == "" || a.TemplateID == templateID)
	}, false), nil
}

func (m *MemoryStore) ActiveAgentSessions(_ context.Context) ([]AgentSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.agentSessionsWhere(func(a AgentSession) bool {
		return a.State != AgentStateEnded && a.State != AgentStateFailed
	}, false), nil
}

func (m *MemoryStore) AgentSessionsByTemplates(_ context.Context, templateIDs []string, limit int) ([]AgentSession, error) {
	if limit < 1 {
		limit = DefaultAgentSessionListLimit
	}
	want := map[string]bool{}
	for _, id := range templateIDs {
		want[id] = true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := m.agentSessionsWhere(func(a AgentSession) bool { return want[a.TemplateID] }, true)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// PutAgentRunToken replaces the session's token; an unknown session is
// ErrNotFound, a hash already used by another session ErrConflict.
func (m *MemoryStore) PutAgentRunToken(_ context.Context, t AgentRunToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agentSessions[t.SessionID]; !ok {
		return storeerr.ErrNotFound
	}
	for sid, other := range m.agentRunTokens {
		if other.TokenHash == t.TokenHash && sid != t.SessionID {
			return storeerr.ErrConflict
		}
	}
	t.CreatedAt, t.ExpiresAt = t.CreatedAt.UTC(), t.ExpiresAt.UTC()
	m.agentRunTokens[t.SessionID] = t
	return nil
}

func (m *MemoryStore) AgentRunTokenByHash(_ context.Context, hash string) (AgentRunToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, t := range m.agentRunTokens {
		if t.TokenHash == hash {
			return t, nil
		}
	}
	return AgentRunToken{}, storeerr.ErrNotFound
}

func (m *MemoryStore) AgentRunTokenBySession(_ context.Context, sessionID string) (AgentRunToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.agentRunTokens[sessionID]
	if !ok {
		return AgentRunToken{}, storeerr.ErrNotFound
	}
	return t, nil
}

func (m *MemoryStore) RevokeAgentRunToken(_ context.Context, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.agentRunTokens[sessionID]
	if !ok {
		return storeerr.ErrNotFound
	}
	t.Revoked = true
	m.agentRunTokens[sessionID] = t
	return nil
}

// setTokenLinks replaces tokenID's set in links after checking every member
// with known; an unknown member is ErrNotFound and changes nothing. The token
// itself cannot be checked (tokens live in portal.MemoryDirectory).
func setTokenLinks(links map[string]map[string]struct{}, tokenID string, ids []string, known func(string) bool) error {
	for _, id := range ids {
		if !known(id) {
			return storeerr.ErrNotFound
		}
	}
	links[tokenID] = setOf(ids)
	return nil
}

func (m *MemoryStore) SetTokenAgents(_ context.Context, tokenID string, templateIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return setTokenLinks(m.tokenAgents, tokenID, templateIDs, func(id string) bool { _, ok := m.agentTemplates[id]; return ok })
}

func (m *MemoryStore) TokenAgents(_ context.Context, tokenID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedKeys(m.tokenAgents[tokenID]), nil
}

func (m *MemoryStore) SetTokenVaultEntries(_ context.Context, tokenID string, entryIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return setTokenLinks(m.tokenVaultEntries, tokenID, entryIDs, func(id string) bool { _, ok := m.vaultEntries[id]; return ok })
}

func (m *MemoryStore) TokenVaultEntries(_ context.Context, tokenID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedKeys(m.tokenVaultEntries[tokenID]), nil
}

// --- Vault ---

func ownerKey(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// CreateVaultEntry mirrors the SQL insert: a duplicate id, or a name already
// used by the same owner (or by another shared entry), is ErrConflict.
func (m *MemoryStore) CreateVaultEntry(_ context.Context, e VaultEntry) (VaultEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vaultEntries[e.ID]; ok {
		return VaultEntry{}, storeerr.ErrConflict
	}
	for _, other := range m.vaultEntries {
		if other.Name == e.Name && ownerKey(other.OwnerUserID) == ownerKey(e.OwnerUserID) {
			return VaultEntry{}, storeerr.ErrConflict
		}
	}
	m.vaultEntries[e.ID] = copyVaultEntry(e)
	return copyVaultEntry(e), nil
}

// UpdateVaultEntry keeps id, owner_user_id, name and created_at.
func (m *MemoryStore) UpdateVaultEntry(_ context.Context, e VaultEntry) (VaultEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.vaultEntries[e.ID]
	if !ok {
		return VaultEntry{}, storeerr.ErrNotFound
	}
	e.OwnerUserID, e.Name, e.CreatedAt = cur.OwnerUserID, cur.Name, cur.CreatedAt
	m.vaultEntries[e.ID] = copyVaultEntry(e)
	return copyVaultEntry(e), nil
}

// DeleteVaultEntry cascades to the grants and links; the access log stays.
func (m *MemoryStore) DeleteVaultEntry(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vaultEntries[id]; !ok {
		return storeerr.ErrNotFound
	}
	delete(m.vaultEntries, id)
	delete(m.vaultEntryAgents, id)
	for _, set := range m.resourceGroupVaultEntries {
		delete(set, id)
	}
	for _, set := range m.tokenVaultEntries {
		delete(set, id)
	}
	return nil
}

func (m *MemoryStore) VaultEntryByID(_ context.Context, id string) (VaultEntry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.vaultEntries[id]
	if !ok {
		return VaultEntry{}, storeerr.ErrNotFound
	}
	return copyVaultEntry(e), nil
}

func (m *MemoryStore) VaultEntriesByOwner(_ context.Context, ownerUserID *string) ([]VaultEntry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]VaultEntry, 0)
	for _, e := range m.vaultEntries {
		if ownerKey(e.OwnerUserID) == ownerKey(ownerUserID) && (e.OwnerUserID == nil) == (ownerUserID == nil) {
			out = append(out, copyVaultEntry(e))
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

// SetVaultEntryAgents replaces the entry's grants; an unknown entry or
// template is ErrNotFound and changes nothing.
func (m *MemoryStore) SetVaultEntryAgents(_ context.Context, entryID string, templateIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vaultEntries[entryID]; !ok {
		return storeerr.ErrNotFound
	}
	return setTokenLinks(m.vaultEntryAgents, entryID, templateIDs, func(id string) bool { _, ok := m.agentTemplates[id]; return ok })
}

func (m *MemoryStore) VaultEntryAgents(_ context.Context, entryID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedKeys(m.vaultEntryAgents[entryID]), nil
}

func (m *MemoryStore) SetVaultEntryResourceGroups(_ context.Context, entryID string, rgIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vaultEntries[entryID]; !ok {
		return storeerr.ErrNotFound
	}
	return m.setGroupLinks(m.resourceGroupVaultEntries, entryID, rgIDs)
}

func (m *MemoryStore) VaultEntryIDsInResourceGroups(_ context.Context, rgIDs []string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return idsInGroups(m.resourceGroupVaultEntries, rgIDs), nil
}

// AppendVaultAccess appends the row; an empty id is generated, a duplicate id
// is ErrConflict.
func (m *MemoryStore) AppendVaultAccess(_ context.Context, a VaultAccess) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a.ID == "" {
		a.ID = NewVaultAccessID()
	}
	for _, other := range m.vaultAccess {
		if other.ID == a.ID {
			return storeerr.ErrConflict
		}
	}
	a.At = a.At.UTC()
	m.vaultAccess = append(m.vaultAccess, a)
	return nil
}

func (m *MemoryStore) VaultAccessByEntry(_ context.Context, entryID string, limit int) ([]VaultAccess, error) {
	if limit < 1 {
		limit = 100
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]VaultAccess, 0)
	for _, a := range m.vaultAccess {
		if a.EntryID == entryID {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.After(out[j].At)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// VaultAccessCountsBySession counts the log rows of each given session id.
func (m *MemoryStore) VaultAccessCountsBySession(_ context.Context, sessionIDs []string) (map[string]int64, error) {
	want := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		want[id] = true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]int64)
	for _, a := range m.vaultAccess {
		if a.AgentSessionID != "" && want[a.AgentSessionID] {
			out[a.AgentSessionID]++
		}
	}
	return out, nil
}
