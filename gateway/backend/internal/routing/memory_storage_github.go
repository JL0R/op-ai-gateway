// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"op-ai-gateway/internal/storeerr"
)

// CreateGitHubSource mirrors the unique (server_id, repo) and the server
// foreign key.
func (m *MemoryStore) CreateGitHubSource(_ context.Context, src GitHubSource) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[src.ServerID]; !ok {
		return storeerr.ErrNotFound
	}
	for _, o := range m.githubSources {
		if o.ID == src.ID || (o.ServerID == src.ServerID && o.Repo == src.Repo) {
			return ErrGitHubSourceExists
		}
	}
	src.LastCheckedAt, src.CreatedAt = src.LastCheckedAt.UTC(), src.CreatedAt.UTC()
	m.githubSources[src.ID] = CloneGitHubSource(src)
	return nil
}

// GitHubSources lists the server's sources ordered by repo, then id.
func (m *MemoryStore) GitHubSources(_ context.Context, serverID string) ([]GitHubSource, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]GitHubSource, 0)
	for _, src := range m.githubSources {
		if src.ServerID == serverID {
			out = append(out, CloneGitHubSource(src))
		}
	}
	SortGitHubSources(out)
	return out, nil
}

// UpdateGitHubSource writes every field but the identity and creation time.
func (m *MemoryStore) UpdateGitHubSource(_ context.Context, src GitHubSource) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.githubSources[src.ID]
	if !ok {
		return ErrGitHubSourceNotFound
	}
	next := CloneGitHubSource(src)
	next.ServerID, next.Repo, next.CreatedAt = cur.ServerID, cur.Repo, cur.CreatedAt
	next.LastCheckedAt = next.LastCheckedAt.UTC()
	m.githubSources[src.ID] = next
	return nil
}

// DeleteGitHubSource removes a source.
func (m *MemoryStore) DeleteGitHubSource(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.githubSources[id]; !ok {
		return ErrGitHubSourceNotFound
	}
	delete(m.githubSources, id)
	return nil
}
