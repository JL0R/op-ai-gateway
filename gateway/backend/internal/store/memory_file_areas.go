// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemoryFileAreaStore is the volatile twin of the SQL file-area tables, for the
// memory driver. It enforces by hand what the schema enforces: a unique id, one
// live area per owner/scope/ref, and the secret cascade on delete. It does not
// check the storage server reference (there is no server table here).
type MemoryFileAreaStore struct {
	mu      sync.Mutex
	areas   map[string]FileArea
	secrets map[string][]FileAreaSecret // area id -> secrets in insertion order
}

// NewMemoryFileAreaStore returns an empty store.
func NewMemoryFileAreaStore() *MemoryFileAreaStore {
	return &MemoryFileAreaStore{areas: map[string]FileArea{}, secrets: map[string][]FileAreaSecret{}}
}

func copyFileArea(a FileArea) FileArea {
	a.UsageAt = copyTimePtr(a.UsageAt)
	a.DeletedAt = copyTimePtr(a.DeletedAt)
	a.LastCompactedAt = copyTimePtr(a.LastCompactedAt)
	a.RetentionAllSeconds = copyInt64Ptr(a.RetentionAllSeconds)
	a.RetentionHourlySeconds = copyInt64Ptr(a.RetentionHourlySeconds)
	a.RetentionDailySeconds = copyInt64Ptr(a.RetentionDailySeconds)
	return a
}

func copyInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}

func copyTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

func (m *MemoryFileAreaStore) CreateFileArea(_ context.Context, area FileArea, secret FileAreaSecret) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, taken := m.areas[area.ID]; taken {
		return ErrConflict
	}
	if area.DeletedAt == nil {
		for _, other := range m.areas {
			if other.DeletedAt == nil && other.OwnerKind == area.OwnerKind && other.OwnerID == area.OwnerID &&
				other.Scope == area.Scope && other.ScopeRef == area.ScopeRef {
				return ErrConflict
			}
		}
	}
	secret.AreaID = area.ID
	m.areas[area.ID] = copyFileArea(area)
	m.secrets[area.ID] = []FileAreaSecret{secret}
	return nil
}

func (m *MemoryFileAreaStore) FileAreaByID(_ context.Context, id string) (FileArea, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.areas[id]
	if !ok {
		return FileArea{}, ErrNotFound
	}
	return copyFileArea(a), nil
}

func (m *MemoryFileAreaStore) LiveFileAreaFor(_ context.Context, ownerKind, ownerID, scope, scopeRef string) (FileArea, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.areas {
		if a.DeletedAt == nil && a.OwnerKind == ownerKind && a.OwnerID == ownerID && a.Scope == scope && a.ScopeRef == scopeRef {
			return copyFileArea(a), nil
		}
	}
	return FileArea{}, ErrNotFound
}

func (m *MemoryFileAreaStore) list(keep func(FileArea) bool) []FileArea {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []FileArea{}
	for _, a := range m.areas {
		if keep(a) {
			out = append(out, copyFileArea(a))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (m *MemoryFileAreaStore) FileAreasByOwner(_ context.Context, ownerKind, ownerID string) ([]FileArea, error) {
	return m.list(func(a FileArea) bool { return a.DeletedAt == nil && a.OwnerKind == ownerKind && a.OwnerID == ownerID }), nil
}

func (m *MemoryFileAreaStore) FileAreasByOwnerTree(_ context.Context, ownerKind, ownerID string) ([]FileArea, error) {
	return m.list(func(a FileArea) bool {
		return a.DeletedAt == nil && a.OwnerKind == ownerKind && (a.OwnerID == ownerID || strings.HasPrefix(a.OwnerID, ownerID+"/"))
	}), nil
}

func (m *MemoryFileAreaStore) FileAreasByOwnerKind(_ context.Context, ownerKind string) ([]FileArea, error) {
	return m.list(func(a FileArea) bool { return a.DeletedAt == nil && a.OwnerKind == ownerKind }), nil
}

func (m *MemoryFileAreaStore) FileAreasOnServer(_ context.Context, serverID string) ([]FileArea, error) {
	return m.list(func(a FileArea) bool { return a.StorageServerID == serverID }), nil
}

func (m *MemoryFileAreaStore) AllFileAreas(_ context.Context) ([]FileArea, error) {
	return m.list(func(FileArea) bool { return true }), nil
}

func (m *MemoryFileAreaStore) mutate(id string, fn func(*FileArea)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.areas[id]
	if !ok {
		return ErrNotFound
	}
	fn(&a)
	m.areas[id] = a
	return nil
}

func (m *MemoryFileAreaStore) UpdateFileAreaQuota(_ context.Context, id string, quota int64) error {
	return m.mutate(id, func(a *FileArea) { a.QuotaBytes, a.UpdatedAt = quota, time.Now().UTC() })
}

func (m *MemoryFileAreaStore) UpdateFileAreaSettings(_ context.Context, id string, c FileAreaSettings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.areas[id]
	if !ok {
		return ErrNotFound
	}
	if c.Expect != nil && !sameSettings(FileAreaSettingsOf(a), *c.Expect) {
		return ErrConflict
	}
	if c.QuotaBytes != nil {
		a.QuotaBytes = *c.QuotaBytes
	}
	if r := c.Retention; r != nil {
		a.RetentionAllSeconds, a.RetentionHourlySeconds, a.RetentionDailySeconds = copyInt64Ptr(r.AllSeconds), copyInt64Ptr(r.HourlySeconds), copyInt64Ptr(r.DailySeconds)
	}
	a.UpdatedAt = time.Now().UTC()
	m.areas[id] = a
	return nil
}

func sameSettings(a, b FileAreaSettingsState) bool {
	return a.QuotaBytes == b.QuotaBytes && bandOrNone(a.Retention.AllSeconds) == bandOrNone(b.Retention.AllSeconds) &&
		bandOrNone(a.Retention.HourlySeconds) == bandOrNone(b.Retention.HourlySeconds) &&
		bandOrNone(a.Retention.DailySeconds) == bandOrNone(b.Retention.DailySeconds)
}

func (m *MemoryFileAreaStore) RecordFileAreaUsage(_ context.Context, id string, used int64, headSeq uint64, sinceCheckpoint int64, at time.Time) error {
	return m.mutate(id, func(a *FileArea) {
		a.UsedBytes, a.HeadSeq, a.EntriesSinceCheckpoint, a.UsageAt = used, headSeq, sinceCheckpoint, copyTimePtr(&at)
	})
}

func (m *MemoryFileAreaStore) MarkFileAreaCompacted(_ context.Context, id string, at time.Time) error {
	return m.mutate(id, func(a *FileArea) { a.LastCompactedAt = copyTimePtr(&at) })
}

func (m *MemoryFileAreaStore) SoftDeleteFileArea(_ context.Context, id string, at time.Time) error {
	return m.mutate(id, func(a *FileArea) {
		if a.DeletedAt == nil {
			a.DeletedAt = copyTimePtr(&at)
		}
		a.UpdatedAt = at.UTC()
	})
}

// SoftDeleteFileAreaOwnedBy mirrors SQLStore.SoftDeleteFileAreaOwnedBy.
func (m *MemoryFileAreaStore) SoftDeleteFileAreaOwnedBy(_ context.Context, id, ownerKind, ownerID string, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.areas[id]
	if !ok || a.DeletedAt != nil || a.OwnerKind != ownerKind || a.OwnerID != ownerID {
		return false, nil
	}
	a.DeletedAt = copyTimePtr(&at)
	a.UpdatedAt = at.UTC()
	m.areas[id] = a
	return true, nil
}

// ReassignLiveFileAreaOwner mirrors SQLStore.ReassignLiveFileAreaOwner.
func (m *MemoryFileAreaStore) ReassignLiveFileAreaOwner(_ context.Context, ownerKind, fromOwnerID, toOwnerID, scope, scopeRef string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	matches := func(a FileArea, owner string) bool {
		return a.DeletedAt == nil && a.OwnerKind == ownerKind && a.OwnerID == owner && a.Scope == scope && a.ScopeRef == scopeRef
	}
	var moving string
	for id, a := range m.areas {
		if matches(a, fromOwnerID) {
			moving = id
		}
	}
	if moving == "" {
		return false, nil
	}
	if fromOwnerID == toOwnerID {
		return true, nil
	}
	for _, a := range m.areas {
		if matches(a, toOwnerID) {
			return false, ErrConflict
		}
	}
	a := m.areas[moving]
	a.OwnerID = toOwnerID
	m.areas[moving] = a
	return true, nil
}

func (m *MemoryFileAreaStore) DeleteFileArea(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.areas[id]; !ok {
		return ErrNotFound
	}
	delete(m.areas, id)
	delete(m.secrets, id)
	return nil
}

func (m *MemoryFileAreaStore) FileAreaSecrets(_ context.Context, areaID string) ([]FileAreaSecret, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]FileAreaSecret, len(m.secrets[areaID]))
	copy(out, m.secrets[areaID])
	sort.Slice(out, func(i, j int) bool { return out[i].Principal < out[j].Principal })
	return out, nil
}

func (m *MemoryFileAreaStore) PutFileAreaSecret(_ context.Context, sec FileAreaSecret) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.areas[sec.AreaID]; !ok {
		return ErrNotFound
	}
	list := m.secrets[sec.AreaID]
	for i := range list {
		if list[i].Principal == sec.Principal {
			list[i] = sec
			return nil
		}
	}
	m.secrets[sec.AreaID] = append(list, sec)
	return nil
}

// FileAreaSecretPrincipals mirrors the SQL store.
func (m *MemoryFileAreaStore) FileAreaSecretPrincipals(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	out := []string{}
	for _, list := range m.secrets {
		for _, sec := range list {
			if strings.HasPrefix(sec.Principal, prefix) && !seen[sec.Principal] {
				seen[sec.Principal] = true
				out = append(out, sec.Principal)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func (m *MemoryFileAreaStore) DeleteFileAreaSecretsByPrincipal(_ context.Context, principal string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := []string{}
	for id, list := range m.secrets {
		kept := list[:0]
		for _, sec := range list {
			if sec.Principal == principal {
				ids = append(ids, id)
				continue
			}
			kept = append(kept, sec)
		}
		m.secrets[id] = kept
	}
	sort.Strings(ids)
	return ids, nil
}
