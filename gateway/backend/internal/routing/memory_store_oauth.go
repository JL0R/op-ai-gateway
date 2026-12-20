// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"op-ai-gateway/internal/storeerr"
	"sort"
	"time"
)

// --- OAuthStore: clients, grants, codes, tokens (migration 152) ---

func copyOAuthClient(c OAuthClient) OAuthClient {
	c.RedirectURIs = append([]string{}, c.RedirectURIs...)
	c.CreatedAt, c.LastUsedAt, c.FetchedAt = c.CreatedAt.UTC(), c.LastUsedAt.UTC(), c.FetchedAt.UTC()
	return c
}

func copyOAuthGrant(g OAuthGrant) OAuthGrant {
	g.CreatedAt, g.LastUsedAt = g.CreatedAt.UTC(), g.LastUsedAt.UTC()
	return g
}

func copyOAuthToken(t OAuthToken) OAuthToken {
	t.ExpiresAt = t.ExpiresAt.UTC()
	if t.RotatedAt != nil {
		r := t.RotatedAt.UTC()
		t.RotatedAt = &r
	}
	return t
}

// UpsertOAuthClient mirrors the SQL upsert: a known client_id keeps id, kind and
// created_at.
func (m *MemoryStore) UpsertOAuthClient(_ context.Context, c OAuthClient) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.oauthClients[c.ClientID]; ok {
		cur.ClientName, cur.RedirectURIs, cur.FetchedAt = c.ClientName, c.RedirectURIs, c.FetchedAt
		m.oauthClients[c.ClientID] = copyOAuthClient(cur)
		return nil
	}
	m.oauthClients[c.ClientID] = copyOAuthClient(c)
	return nil
}

// OAuthClient returns the client by client_id.
func (m *MemoryStore) OAuthClient(_ context.Context, clientID string) (OAuthClient, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.oauthClients[clientID]
	if !ok {
		return OAuthClient{}, storeerr.ErrNotFound
	}
	return copyOAuthClient(c), nil
}

// TouchOAuthClient sets last_used_at.
func (m *MemoryStore) TouchOAuthClient(_ context.Context, clientID string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.oauthClients[clientID]; ok {
		c.LastUsedAt = at.UTC()
		m.oauthClients[clientID] = c
	}
	return nil
}

// PruneOAuthClients deletes the clients last used before unusedBefore.
func (m *MemoryStore) PruneOAuthClients(_ context.Context, unusedBefore time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	granted := map[string]bool{}
	for _, g := range m.oauthGrants {
		granted[g.ClientID] = true
	}
	for id, c := range m.oauthClients {
		if c.LastUsedAt.Before(unusedBefore) && !granted[c.ClientID] {
			delete(m.oauthClients, id)
			n++
		}
	}
	return n, nil
}

// CreateOAuthGrant mirrors the SQL insert: a duplicate id is ErrConflict.
func (m *MemoryStore) CreateOAuthGrant(_ context.Context, g OAuthGrant) (OAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.oauthGrants[g.ID]; ok {
		return OAuthGrant{}, storeerr.ErrConflict
	}
	m.oauthGrants[g.ID] = copyOAuthGrant(g)
	return copyOAuthGrant(g), nil
}

// OAuthGrant returns the grant.
func (m *MemoryStore) OAuthGrant(_ context.Context, id string) (OAuthGrant, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	g, ok := m.oauthGrants[id]
	if !ok {
		return OAuthGrant{}, storeerr.ErrNotFound
	}
	return copyOAuthGrant(g), nil
}

func (m *MemoryStore) oauthGrantsWhere(match func(OAuthGrant) bool) []OAuthGrant {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []OAuthGrant{}
	for _, g := range m.oauthGrants {
		if match(g) {
			out = append(out, copyOAuthGrant(g))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// OAuthGrantsByUser lists the user's grants, newest first.
func (m *MemoryStore) OAuthGrantsByUser(_ context.Context, userID string) ([]OAuthGrant, error) {
	return m.oauthGrantsWhere(func(g OAuthGrant) bool { return g.UserID == userID }), nil
}

// OAuthGrantsByParentToken lists the grants inheriting from the token, newest first.
func (m *MemoryStore) OAuthGrantsByParentToken(_ context.Context, tokenID string) ([]OAuthGrant, error) {
	return m.oauthGrantsWhere(func(g OAuthGrant) bool { return g.ParentTokenID == tokenID }), nil
}

// OAuthGrantCountsByUser counts the grants per user.
func (m *MemoryStore) OAuthGrantCountsByUser(context.Context) (map[string]int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]int{}
	for _, g := range m.oauthGrants {
		out[g.UserID]++
	}
	return out, nil
}

// TouchOAuthGrant sets last_used_at.
func (m *MemoryStore) TouchOAuthGrant(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g, ok := m.oauthGrants[id]; ok {
		g.LastUsedAt = at.UTC()
		m.oauthGrants[id] = g
	}
	return nil
}

// DeleteOAuthGrant deletes the grant and its tokens.
func (m *MemoryStore) DeleteOAuthGrant(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.oauthGrants[id]; !ok {
		return storeerr.ErrNotFound
	}
	delete(m.oauthGrants, id)
	for h, t := range m.oauthTokens {
		if t.GrantID == id {
			delete(m.oauthTokens, h)
		}
	}
	return nil
}

// PruneOAuthGrants deletes the grants created before createdBefore that have no
// token unexpired at now, and their tokens.
func (m *MemoryStore) PruneOAuthGrants(_ context.Context, now, createdBefore time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	live := map[string]bool{}
	for _, t := range m.oauthTokens {
		if t.ExpiresAt.After(now) {
			live[t.GrantID] = true
		}
	}
	swept := map[string]bool{}
	for id, g := range m.oauthGrants {
		if g.CreatedAt.Before(createdBefore) && !live[id] {
			delete(m.oauthGrants, id)
			swept[id] = true
		}
	}
	for h, t := range m.oauthTokens {
		if swept[t.GrantID] {
			delete(m.oauthTokens, h)
		}
	}
	return int64(len(swept)), nil
}

// InsertOAuthCode mirrors the SQL insert: a duplicate hash is ErrConflict.
func (m *MemoryStore) InsertOAuthCode(_ context.Context, c OAuthCode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.oauthCodes[c.CodeHash]; ok {
		return storeerr.ErrConflict
	}
	c.ExpiresAt = c.ExpiresAt.UTC()
	m.oauthCodes[c.CodeHash] = c
	return nil
}

// ConsumeOAuthCode marks the code used once; see routing.OAuthStore.
func (m *MemoryStore) ConsumeOAuthCode(_ context.Context, hash string) (OAuthCode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.oauthCodes[hash]
	if !ok {
		return OAuthCode{}, storeerr.ErrNotFound
	}
	if c.Used {
		c.Reused = true
		m.oauthCodes[hash] = c
		return OAuthCode{}, storeerr.ErrConflict
	}
	out := c
	c.Used = true
	m.oauthCodes[hash] = c
	return out, nil
}

// OAuthCode returns the code as stored; see routing.OAuthStore.
func (m *MemoryStore) OAuthCode(_ context.Context, hash string) (OAuthCode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.oauthCodes[hash]
	if !ok {
		return OAuthCode{}, storeerr.ErrNotFound
	}
	return c, nil
}

// InsertOAuthToken mirrors the SQL insert: a duplicate hash is ErrConflict and
// an unknown grant ErrNotFound.
func (m *MemoryStore) InsertOAuthToken(_ context.Context, t OAuthToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.oauthGrants[t.GrantID]; !ok {
		return storeerr.ErrNotFound
	}
	if _, ok := m.oauthTokens[t.TokenHash]; ok {
		return storeerr.ErrConflict
	}
	m.oauthTokens[t.TokenHash] = copyOAuthToken(t)
	return nil
}

// OAuthTokenByHash returns the token.
func (m *MemoryStore) OAuthTokenByHash(_ context.Context, hash string) (OAuthToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.oauthTokens[hash]
	if !ok {
		return OAuthToken{}, storeerr.ErrNotFound
	}
	return copyOAuthToken(t), nil
}

// RotateOAuthToken sets rotated_at once; a second rotation is ErrConflict.
func (m *MemoryStore) RotateOAuthToken(_ context.Context, hash string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.oauthTokens[hash]
	if !ok {
		return storeerr.ErrNotFound
	}
	if t.RotatedAt != nil {
		return storeerr.ErrConflict
	}
	r := at.UTC()
	t.RotatedAt = &r
	m.oauthTokens[hash] = t
	return nil
}

// RevokeOAuthFamily marks every token of the family revoked.
func (m *MemoryStore) RevokeOAuthFamily(_ context.Context, familyID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for h, t := range m.oauthTokens {
		if t.FamilyID == familyID {
			t.Revoked = true
			m.oauthTokens[h] = t
		}
	}
	return nil
}

// PruneOAuth deletes the codes and tokens that expired before now.
func (m *MemoryStore) PruneOAuth(_ context.Context, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for h, c := range m.oauthCodes {
		if c.ExpiresAt.Before(now) {
			delete(m.oauthCodes, h)
			n++
		}
	}
	for h, t := range m.oauthTokens {
		if t.ExpiresAt.Before(now) {
			delete(m.oauthTokens, h)
			n++
		}
	}
	return n, nil
}
