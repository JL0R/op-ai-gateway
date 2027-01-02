// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"maps"
	"sort"
	"time"
)

// --- WorkloadImageSwitchStore: image switches of a definition (migration 174) ---

func copyWorkloadImageSwitch(sw WorkloadImageSwitch) WorkloadImageSwitch {
	if sw.AppliedAt != nil {
		t := *sw.AppliedAt
		sw.AppliedAt = &t
	}
	if sw.FirstStartedAt != nil {
		t := *sw.FirstStartedAt
		sw.FirstStartedAt = &t
	}
	return sw
}

// CreateWorkloadImageSwitch stores the switch; a duplicate id is an error,
// like the primary key.
func (m *MemoryStore) CreateWorkloadImageSwitch(_ context.Context, sw WorkloadImageSwitch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.workloadImageSwitches[sw.ID]; ok {
		return errors.New("workload image switch already exists")
	}
	m.workloadImageSwitches[sw.ID] = copyWorkloadImageSwitch(sw)
	return nil
}

// UpdateWorkloadImageSwitch mirrors the SQL update: identity columns and
// created_at stay.
func (m *MemoryStore) UpdateWorkloadImageSwitch(_ context.Context, sw WorkloadImageSwitch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.workloadImageSwitches[sw.ID]
	if !ok {
		return ErrWorkloadImageSwitchNotFound
	}
	cur.ToImage, cur.Mode, cur.State, cur.ErrorCode = sw.ToImage, sw.Mode, sw.State, sw.ErrorCode
	cur.UpdatedAt, cur.AppliedAt = sw.UpdatedAt, sw.AppliedAt
	m.workloadImageSwitches[sw.ID] = copyWorkloadImageSwitch(cur)
	return nil
}

// NoteWorkloadImageSwitchFirstStart mirrors the SQL set-once update.
func (m *MemoryStore) NoteWorkloadImageSwitchFirstStart(_ context.Context, id string, at time.Time) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.workloadImageSwitches[id]
	if !ok {
		return time.Time{}, ErrWorkloadImageSwitchNotFound
	}
	if cur.FirstStartedAt == nil {
		t := at.UTC()
		cur.FirstStartedAt = &t
		m.workloadImageSwitches[id] = cur
	}
	return *cur.FirstStartedAt, nil
}

// WorkloadImageSwitch returns the switch by id.
func (m *MemoryStore) WorkloadImageSwitch(_ context.Context, id string) (WorkloadImageSwitch, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sw, ok := m.workloadImageSwitches[id]
	if !ok {
		return WorkloadImageSwitch{}, ErrWorkloadImageSwitchNotFound
	}
	return copyWorkloadImageSwitch(sw), nil
}

// WorkloadImageSwitchesByContainer lists newest first, ties by id descending.
func (m *MemoryStore) WorkloadImageSwitchesByContainer(_ context.Context, containerID string) ([]WorkloadImageSwitch, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]WorkloadImageSwitch, 0)
	for _, sw := range m.workloadImageSwitches {
		if sw.ContainerID == containerID {
			out = append(out, copyWorkloadImageSwitch(sw))
		}
	}
	sort.Slice(out, func(i, j int) bool { return workloadImageSwitchNewer(out[i], out[j]) })
	return out, nil
}

// OpenWorkloadImageSwitches lists queued and waiting_idle switches, oldest
// first, ties by id.
func (m *MemoryStore) OpenWorkloadImageSwitches(_ context.Context) ([]WorkloadImageSwitch, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]WorkloadImageSwitch, 0)
	for _, sw := range m.workloadImageSwitches {
		if sw.State == WorkloadImageSwitchQueued || sw.State == WorkloadImageSwitchWaitingIdle {
			out = append(out, copyWorkloadImageSwitch(sw))
		}
	}
	sort.Slice(out, func(i, j int) bool { return workloadImageSwitchNewer(out[j], out[i]) })
	return out, nil
}

// workloadImageSwitchNewer orders by created_at, then id.
func workloadImageSwitchNewer(a, b WorkloadImageSwitch) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}

// --- workload image problem dismissals (migration 177) ---

// DismissWorkloadImageProblem upserts the dismissal, like the SQL store.
func (m *MemoryStore) DismissWorkloadImageProblem(_ context.Context, key, _ string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.workloadImageProblemDismissals[key] = at.UTC()
	return nil
}

// WorkloadImageProblemDismissals returns a copy of the dismissals.
func (m *MemoryStore) WorkloadImageProblemDismissals(_ context.Context) (map[string]time.Time, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return maps.Clone(m.workloadImageProblemDismissals), nil
}
