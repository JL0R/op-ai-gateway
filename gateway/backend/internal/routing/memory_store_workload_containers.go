// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"maps"
	"op-ai-gateway/internal/storeerr"
	"sort"
	"time"
)

// --- WorkloadContainerStore: Docker container definitions (migration 146) ---

func copyWorkloadContainer(c WorkloadContainer) WorkloadContainer {
	if c.Port != nil {
		p := *c.Port
		c.Port = &p
	}
	if c.CPUMillis != nil {
		v := *c.CPUMillis
		c.CPUMillis = &v
	}
	c.WorkloadType = NormalizeWorkloadType(c.WorkloadType)
	c.Isolation = NormalizeWorkloadIsolation(c.Isolation)
	// Like the SQL reader, never nil.
	c.Args = append([]string{}, c.Args...)
	c.Env = maps.Clone(c.Env)
	if c.Env == nil {
		c.Env = map[string]string{}
	}
	c.Volumes = CopyWorkloadVolumes(c.Volumes)
	return c
}

// CreateWorkloadContainer mirrors the SQL insert: a duplicate id or slug is
// ErrConflict, an unknown server ErrNotFound (the FK).
func (m *MemoryStore) CreateWorkloadContainer(_ context.Context, c WorkloadContainer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[c.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.workloadContainers[c.ID]; ok {
		return storeerr.ErrConflict
	}
	for _, other := range m.workloadContainers {
		if other.Slug == c.Slug {
			return storeerr.ErrConflict
		}
	}
	m.workloadContainers[c.ID] = copyWorkloadContainer(c)
	return nil
}

// UpdateWorkloadContainer keeps id, slug, created_by and created_at, like the
// SQL update. An unknown id is ErrNotFound; an unknown new server too.
func (m *MemoryStore) UpdateWorkloadContainer(_ context.Context, c WorkloadContainer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.workloadContainers[c.ID]
	if !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.servers[c.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	c.Slug, c.CreatedBy, c.CreatedAt = cur.Slug, cur.CreatedBy, cur.CreatedAt
	m.workloadContainers[c.ID] = copyWorkloadContainer(c)
	return nil
}

// DeleteWorkloadContainer cascades to the secrets and the resource-group links.
func (m *MemoryStore) DeleteWorkloadContainer(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.workloadContainers[id]; !ok {
		return storeerr.ErrNotFound
	}
	m.deleteWorkloadContainerLocked(id)
	return nil
}

// deleteWorkloadContainerLocked drops the definition and everything that
// cascades from it (workload_container_secrets, resource_group_containers).
// Callers must hold m.mu for writing.
func (m *MemoryStore) deleteWorkloadContainerLocked(id string) {
	delete(m.workloadContainers, id)
	delete(m.workloadContainerSecrets, id)
	for sid, srv := range m.mcpServers {
		if srv.ContainerID == id {
			m.deleteMcpServerLocked(sid)
		}
	}
	for tid, t := range m.agentTemplates {
		if t.ContainerID == id {
			m.deleteAgentTemplateLocked(tid)
		}
	}
	for _, containers := range m.resourceGroupContainers {
		delete(containers, id)
	}
}

// WorkloadContainer returns a copy of the definition or ErrNotFound.
func (m *MemoryStore) WorkloadContainer(_ context.Context, id string) (WorkloadContainer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.workloadContainers[id]
	if !ok {
		return WorkloadContainer{}, storeerr.ErrNotFound
	}
	return copyWorkloadContainer(c), nil
}

// WorkloadContainerBySlug returns a copy of the definition or ErrNotFound.
func (m *MemoryStore) WorkloadContainerBySlug(_ context.Context, slug string) (WorkloadContainer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, c := range m.workloadContainers {
		if c.Slug == slug {
			return copyWorkloadContainer(c), nil
		}
	}
	return WorkloadContainer{}, storeerr.ErrNotFound
}

// WorkloadContainers lists every definition ordered by id.
func (m *MemoryStore) WorkloadContainers(_ context.Context) ([]WorkloadContainer, error) {
	return m.listWorkloadContainers(func(WorkloadContainer) bool { return true }), nil
}

// WorkloadContainersByServer lists a server's definitions ordered by id.
func (m *MemoryStore) WorkloadContainersByServer(_ context.Context, serverID string) ([]WorkloadContainer, error) {
	return m.listWorkloadContainers(func(c WorkloadContainer) bool { return c.ServerID == serverID }), nil
}

func (m *MemoryStore) listWorkloadContainers(keep func(WorkloadContainer) bool) []WorkloadContainer {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]WorkloadContainer, 0, len(m.workloadContainers))
	for _, c := range m.workloadContainers {
		if keep(c) {
			out = append(out, copyWorkloadContainer(c))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// WorkloadContainerSecrets lists the sealed secrets ordered by name.
func (m *MemoryStore) WorkloadContainerSecrets(_ context.Context, id string) ([]WorkloadContainerSecret, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]WorkloadContainerSecret, 0, len(m.workloadContainerSecrets[id]))
	for name, value := range m.workloadContainerSecrets[id] {
		out = append(out, WorkloadContainerSecret{Name: name, Value: value})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ReplaceWorkloadContainerSecrets mirrors the SQL transaction: clear first,
// then set, so a name in both ends up set.
func (m *MemoryStore) ReplaceWorkloadContainerSecrets(_ context.Context, id string, set map[string]string, clearNames []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.workloadContainers[id]; !ok {
		return storeerr.ErrNotFound
	}
	secrets := m.workloadContainerSecrets[id]
	if secrets == nil {
		secrets = map[string]string{}
		m.workloadContainerSecrets[id] = secrets
	}
	for _, name := range clearNames {
		delete(secrets, name)
	}
	maps.Copy(secrets, set)
	return nil
}

// SetResourceGroupContainer mirrors the SQL upsert: a re-link keeps the
// first-seen time; an unknown group or container is ErrNotFound.
func (m *MemoryStore) SetResourceGroupContainer(_ context.Context, rgID, containerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.resourceGroups[rgID]; !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.workloadContainers[containerID]; !ok {
		return storeerr.ErrNotFound
	}
	containers, ok := m.resourceGroupContainers[rgID]
	if !ok {
		containers = map[string]time.Time{}
		m.resourceGroupContainers[rgID] = containers
	}
	if _, had := containers[containerID]; !had {
		containers[containerID] = time.Now().UTC()
	}
	return nil
}

// RemoveResourceGroupContainer is a no-op when the link does not exist.
func (m *MemoryStore) RemoveResourceGroupContainer(_ context.Context, rgID, containerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.resourceGroupContainers[rgID], containerID)
	return nil
}

// ResourceGroupContainers lists the linked container ids in link order.
func (m *MemoryStore) ResourceGroupContainers(_ context.Context, rgID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return sortedByFirstSeen(m.resourceGroupContainers[rgID]), nil
}

// ResourceGroupsByContainer mirrors the SQL join: the groups containerID is
// linked into, sorted by id.
func (m *MemoryStore) ResourceGroupsByContainer(_ context.Context, containerID string) ([]ResourceGroup, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0)
	for rgID, containers := range m.resourceGroupContainers {
		if _, exists := m.resourceGroups[rgID]; !exists {
			continue
		}
		if _, ok := containers[containerID]; ok {
			ids = append(ids, rgID)
		}
	}
	sort.Strings(ids)
	out := make([]ResourceGroup, 0, len(ids))
	for _, id := range ids {
		out = append(out, m.resourceGroups[id])
	}
	return out, nil
}

// ContainerIDsInResourceGroups returns the distinct, sorted container ids
// linked into any of rgIDs.
func (m *MemoryStore) ContainerIDsInResourceGroups(_ context.Context, rgIDs []string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	seen := map[string]struct{}{}
	for _, rgID := range rgIDs {
		for id := range m.resourceGroupContainers[rgID] {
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

// SetServerWorkloadRouter writes only the router port and sealed token.
func (m *MemoryStore) SetServerWorkloadRouter(_ context.Context, serverID string, port int, sealedToken string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[serverID]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.WorkloadRouterPort, server.WorkloadRouterToken = port, sealedToken
	m.servers[serverID] = server
	return nil
}

// SetServerUserAgentsAllowed writes only the user_agents_allowed opt-in.
func (m *MemoryStore) SetServerUserAgentsAllowed(_ context.Context, serverID string, allowed bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[serverID]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.UserAgentsAllowed = allowed
	m.servers[serverID] = server
	return nil
}

// SetServerWorkloadIsolation writes only the workload_isolation policy.
func (m *MemoryStore) SetServerWorkloadIsolation(_ context.Context, serverID, isolation string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	server, ok := m.servers[serverID]
	if !ok {
		return storeerr.ErrNotFound
	}
	server.WorkloadIsolation = NormalizeWorkloadIsolation(isolation)
	m.servers[serverID] = server
	return nil
}
