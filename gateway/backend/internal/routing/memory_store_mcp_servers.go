// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"encoding/json"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"sort"
	"time"
)

// --- McpServerStore: MCP server instances, grants, calls, images (migration 147) ---

// copyMcpServer normalizes a row like the SQL round trip does: settings are
// never empty (default {}), the container id is not stored yet, times are UTC.
func copyMcpServer(s McpServer) McpServer {
	s.Settings = json.RawMessage(append([]byte(nil), s.Settings...))
	if len(s.Settings) == 0 {
		s.Settings = json.RawMessage(`{}`)
	}
	s.ContainerID = ""
	s.CreatedAt, s.UpdatedAt = s.CreatedAt.UTC(), s.UpdatedAt.UTC()
	return s
}

// CreateMcpServer mirrors the SQL insert: a duplicate id or slug is ErrConflict.
func (m *MemoryStore) CreateMcpServer(_ context.Context, s McpServer) (McpServer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mcpServers[s.ID]; ok {
		return McpServer{}, storeerr.ErrConflict
	}
	for _, other := range m.mcpServers {
		if other.Slug == s.Slug {
			return McpServer{}, storeerr.ErrConflict
		}
	}
	m.mcpServers[s.ID] = copyMcpServer(s)
	return copyMcpServer(s), nil
}

// UpdateMcpServer keeps id, slug and created_at, like the SQL update.
func (m *MemoryStore) UpdateMcpServer(_ context.Context, s McpServer) (McpServer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.mcpServers[s.ID]
	if !ok {
		return McpServer{}, storeerr.ErrNotFound
	}
	s.Slug, s.CreatedAt = cur.Slug, cur.CreatedAt
	m.mcpServers[s.ID] = copyMcpServer(s)
	return copyMcpServer(s), nil
}

// DeleteMcpServer cascades to the resource-group links and the image ids; the
// call records stay (the table has no foreign key). Token selections live in
// portal.MemoryDirectory, which RemoveMcpServerFromTokens cleans.
func (m *MemoryStore) DeleteMcpServer(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mcpServers[id]; !ok {
		return storeerr.ErrNotFound
	}
	delete(m.mcpServers, id)
	for _, servers := range m.resourceGroupMcpServers {
		delete(servers, id)
	}
	for imgID, img := range m.mcpImages {
		if img.ServerID == id {
			delete(m.mcpImages, imgID)
		}
	}
	return nil
}

// McpServer returns a copy of the instance or ErrNotFound.
func (m *MemoryStore) McpServer(_ context.Context, id string) (McpServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.mcpServers[id]
	if !ok {
		return McpServer{}, storeerr.ErrNotFound
	}
	return copyMcpServer(s), nil
}

// McpServerBySlug returns a copy of the instance or ErrNotFound.
func (m *MemoryStore) McpServerBySlug(_ context.Context, slug string) (McpServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, s := range m.mcpServers {
		if s.Slug == slug {
			return copyMcpServer(s), nil
		}
	}
	return McpServer{}, storeerr.ErrNotFound
}

// McpServers lists every instance ordered by id.
func (m *MemoryStore) McpServers(_ context.Context) ([]McpServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]McpServer, 0, len(m.mcpServers))
	for _, s := range m.mcpServers {
		out = append(out, copyMcpServer(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// SetResourceGroupMcpServer mirrors the SQL upsert: a re-link keeps the
// first-seen time; an unknown group or server is ErrNotFound.
func (m *MemoryStore) SetResourceGroupMcpServer(_ context.Context, rgID, serverID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.resourceGroups[rgID]; !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.mcpServers[serverID]; !ok {
		return storeerr.ErrNotFound
	}
	servers, ok := m.resourceGroupMcpServers[rgID]
	if !ok {
		servers = map[string]time.Time{}
		m.resourceGroupMcpServers[rgID] = servers
	}
	if _, had := servers[serverID]; !had {
		servers[serverID] = time.Now().UTC()
	}
	return nil
}

// RemoveResourceGroupMcpServer is a no-op when the link does not exist.
func (m *MemoryStore) RemoveResourceGroupMcpServer(_ context.Context, rgID, serverID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.resourceGroupMcpServers[rgID], serverID)
	return nil
}

// ResourceGroupMcpServers lists the linked server ids in link order.
func (m *MemoryStore) ResourceGroupMcpServers(_ context.Context, rgID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedByFirstSeen(m.resourceGroupMcpServers[rgID]), nil
}

// ResourceGroupsByMcpServer lists the ids of the groups the server is linked
// into, sorted.
func (m *MemoryStore) ResourceGroupsByMcpServer(_ context.Context, serverID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0)
	for rgID, servers := range m.resourceGroupMcpServers {
		if _, exists := m.resourceGroups[rgID]; !exists {
			continue
		}
		if _, ok := servers[serverID]; ok {
			out = append(out, rgID)
		}
	}
	sort.Strings(out)
	return out, nil
}

// McpServerIDsInResourceGroups returns the distinct, sorted server ids linked
// into any of rgIDs.
func (m *MemoryStore) McpServerIDsInResourceGroups(_ context.Context, rgIDs []string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	seen := map[string]struct{}{}
	for _, rgID := range rgIDs {
		for id := range m.resourceGroupMcpServers[rgID] {
			seen[id] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// InsertMcpToolCall appends the record. A duplicate id is ErrConflict, like the
// primary key.
func (m *MemoryStore) InsertMcpToolCall(_ context.Context, c McpToolCall) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, other := range m.mcpToolCalls {
		if other.ID == c.ID {
			return storeerr.ErrConflict
		}
	}
	c.At = c.At.UTC()
	m.mcpToolCalls = append(m.mcpToolCalls, c)
	return nil
}

// McpToolCallsByServer lists the server's newest calls first.
func (m *MemoryStore) McpToolCallsByServer(_ context.Context, serverID string, limit int) ([]McpToolCall, error) {
	return m.mcpToolCallsWhere(func(c McpToolCall) bool { return c.ServerID == serverID }, limit), nil
}

// McpToolCallsByToken lists the token's newest calls first.
func (m *MemoryStore) McpToolCallsByToken(_ context.Context, tokenID string, limit int) ([]McpToolCall, error) {
	return m.mcpToolCallsWhere(func(c McpToolCall) bool { return c.TokenID == tokenID }, limit), nil
}

func (m *MemoryStore) mcpToolCallsWhere(keep func(McpToolCall) bool, limit int) []McpToolCall {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]McpToolCall, 0)
	for _, c := range m.mcpToolCalls {
		if keep(c) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.After(out[j].At)
		}
		return out[i].ID > out[j].ID
	})
	limit = max(limit, 0)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// PruneMcpToolCalls deletes the records older than before.
func (m *MemoryStore) PruneMcpToolCalls(_ context.Context, before time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.mcpToolCalls)
	m.mcpToolCalls = slices.DeleteFunc(m.mcpToolCalls, func(c McpToolCall) bool { return c.At.Before(before) })
	return int64(n - len(m.mcpToolCalls)), nil
}

// InsertMcpImage stores the image and evicts the principal's oldest beyond
// maxPerPrincipal, like the SQL transaction.
func (m *MemoryStore) InsertMcpImage(_ context.Context, img McpImage, maxPerPrincipal int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mcpServers[img.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.mcpImages[img.ID]; ok {
		return storeerr.ErrConflict
	}
	img.Blob = append([]byte(nil), img.Blob...)
	img.CreatedAt, img.ExpiresAt = img.CreatedAt.UTC(), img.ExpiresAt.UTC()
	m.mcpImages[img.ID] = img
	if maxPerPrincipal < 1 {
		return nil
	}
	own := make([]McpImage, 0)
	for _, other := range m.mcpImages {
		if other.Principal == img.Principal {
			own = append(own, other)
		}
	}
	if len(own) <= maxPerPrincipal {
		return nil
	}
	sort.Slice(own, func(i, j int) bool {
		if !own[i].CreatedAt.Equal(own[j].CreatedAt) {
			return own[i].CreatedAt.After(own[j].CreatedAt)
		}
		return own[i].ID > own[j].ID
	})
	for _, old := range own[maxPerPrincipal:] {
		delete(m.mcpImages, old.ID)
	}
	return nil
}

// McpImage returns a copy of the image or ErrNotFound.
func (m *MemoryStore) McpImage(_ context.Context, id string) (McpImage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	img, ok := m.mcpImages[id]
	if !ok {
		return McpImage{}, storeerr.ErrNotFound
	}
	img.Blob = append([]byte(nil), img.Blob...)
	return img, nil
}

// PruneExpiredMcpImages deletes the images whose expiry is before now.
func (m *MemoryStore) PruneExpiredMcpImages(_ context.Context, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for id, img := range m.mcpImages {
		if img.ExpiresAt.Before(now) {
			delete(m.mcpImages, id)
			n++
		}
	}
	return n, nil
}
