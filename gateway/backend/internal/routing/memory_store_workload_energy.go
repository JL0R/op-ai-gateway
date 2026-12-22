// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"sort"
	"time"
)

// --- WorkloadEnergyStore: per-minute container CPU and energy (migration 146) ---

type workloadEnergyKey struct {
	containerID string
	instanceKey string
	minute      int64 // UTC minute start, Unix seconds
}

func workloadEnergyMinute(t time.Time) time.Time { return t.UTC().Truncate(time.Minute) }

// AddWorkloadEnergyCPU mirrors the SQL upsert-add: the seconds add up, the
// bucket is left unpriced (an add to a priced bucket reopens it) and names
// already stored are kept.
func (m *MemoryStore) AddWorkloadEnergyCPU(_ context.Context, b WorkloadEnergyBucket) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	start := workloadEnergyMinute(b.BucketStart)
	key := workloadEnergyKey{containerID: b.ContainerID, instanceKey: b.InstanceKey, minute: start.Unix()}
	cur, ok := m.workloadEnergy[key]
	if !ok {
		cur = WorkloadEnergyBucket{
			ContainerID: b.ContainerID, InstanceKey: b.InstanceKey, ContainerName: b.ContainerName,
			ServerID: b.ServerID, ServerName: b.ServerName, BucketStart: start,
		}
	}
	if cur.ContainerName == "" {
		cur.ContainerName = b.ContainerName
	}
	if cur.ServerName == "" {
		cur.ServerName = b.ServerName
	}
	cur.CPUSeconds += b.CPUSeconds
	cur.HostBusySeconds += b.HostBusySeconds
	cur.EnergyWh, cur.EnergyMarginalWh, cur.EnergySource = 0, 0, ""
	m.workloadEnergy[key] = cur
	return nil
}

func sortWorkloadEnergy(bs []WorkloadEnergyBucket) {
	sort.Slice(bs, func(i, j int) bool {
		if !bs[i].BucketStart.Equal(bs[j].BucketStart) {
			return bs[i].BucketStart.Before(bs[j].BucketStart)
		}
		if bs[i].ContainerID != bs[j].ContainerID {
			return bs[i].ContainerID < bs[j].ContainerID
		}
		return bs[i].InstanceKey < bs[j].InstanceKey
	})
}

// UnpricedWorkloadEnergyBuckets mirrors the SQL selection: empty source,
// start in [notBefore, notAfter], oldest first then container id, limited.
func (m *MemoryStore) UnpricedWorkloadEnergyBuckets(_ context.Context, notBefore, notAfter time.Time, limit int) ([]WorkloadEnergyBucket, error) {
	if limit <= 0 {
		limit = DefaultWorkloadEnergyBatch
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]WorkloadEnergyBucket, 0)
	for _, b := range m.workloadEnergy {
		if b.EnergySource == "" && !b.BucketStart.Before(notBefore) && !b.BucketStart.After(notAfter) {
			out = append(out, b)
		}
	}
	sortWorkloadEnergy(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// UnpricedWorkloadEnergyBucketsAfter mirrors the SQL paging form: unpriced,
// (start, container id) strictly after the given pair, start at most
// notAfter, ordered and limited.
func (m *MemoryStore) UnpricedWorkloadEnergyBucketsAfter(_ context.Context, afterStart time.Time, afterContainerID, afterInstanceKey string, notAfter time.Time, limit int) ([]WorkloadEnergyBucket, error) {
	if limit <= 0 {
		limit = DefaultWorkloadEnergyBatch
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]WorkloadEnergyBucket, 0)
	for _, b := range m.workloadEnergy {
		if b.EnergySource != "" || b.BucketStart.Before(afterStart) || b.BucketStart.After(notAfter) {
			continue
		}
		if b.BucketStart.Equal(afterStart) && (b.ContainerID < afterContainerID || (b.ContainerID == afterContainerID && b.InstanceKey <= afterInstanceKey)) {
			continue
		}
		out = append(out, b)
	}
	sortWorkloadEnergy(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// PriceWorkloadEnergyBucket stamps one bucket; an unknown bucket is a no-op.
func (m *MemoryStore) PriceWorkloadEnergyBucket(_ context.Context, containerID, instanceKey string, bucketStart time.Time, wh, marginalWh float64, source string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := workloadEnergyKey{containerID: containerID, instanceKey: instanceKey, minute: workloadEnergyMinute(bucketStart).Unix()}
	cur, ok := m.workloadEnergy[key]
	if !ok {
		return nil
	}
	cur.EnergyWh, cur.EnergyMarginalWh, cur.EnergySource = wh, marginalWh, source
	m.workloadEnergy[key] = cur
	return nil
}

// WorkloadEnergyBuckets lists a server's buckets starting in [from, to).
func (m *MemoryStore) WorkloadEnergyBuckets(_ context.Context, serverID string, from, to time.Time) ([]WorkloadEnergyBucket, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]WorkloadEnergyBucket, 0)
	for _, b := range m.workloadEnergy {
		if b.ServerID == serverID && !b.BucketStart.Before(from) && b.BucketStart.Before(to) {
			out = append(out, b)
		}
	}
	sortWorkloadEnergy(out)
	return out, nil
}

// WorkloadEnergyDaily sums a container's buckets starting in [from, to) per
// UTC day, like the SQL group-by: names and server are the greatest of the
// day, the source the weakest.
func (m *MemoryStore) WorkloadEnergyDaily(_ context.Context, containerID string, from, to time.Time) ([]WorkloadEnergyBucket, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	days := map[int64]*WorkloadEnergyBucket{}
	for _, b := range m.workloadEnergy {
		// The container's own bucket and every instance's add up.
		if b.ContainerID != containerID || b.BucketStart.Before(from) || !b.BucketStart.Before(to) {
			continue
		}
		start := time.Date(b.BucketStart.Year(), b.BucketStart.Month(), b.BucketStart.Day(), 0, 0, 0, 0, time.UTC)
		d, ok := days[start.Unix()]
		if !ok {
			d = &WorkloadEnergyBucket{ContainerID: containerID, BucketStart: start, EnergySource: b.EnergySource}
			days[start.Unix()] = d
		}
		d.ContainerName = max(d.ContainerName, b.ContainerName)
		d.ServerName = max(d.ServerName, b.ServerName)
		d.ServerID = max(d.ServerID, b.ServerID)
		d.CPUSeconds += b.CPUSeconds
		d.HostBusySeconds += b.HostBusySeconds
		d.EnergyWh += b.EnergyWh
		d.EnergyMarginalWh += b.EnergyMarginalWh
		d.EnergySource = WeakerWorkloadEnergySource(d.EnergySource, b.EnergySource)
	}
	out := make([]WorkloadEnergyBucket, 0, len(days))
	for _, d := range days {
		out = append(out, *d)
	}
	sortWorkloadEnergy(out)
	return out, nil
}

// WorkloadEnergyByInstances lists the buckets of the given non-empty instance
// keys starting in [from, to).
func (m *MemoryStore) WorkloadEnergyByInstances(_ context.Context, instanceKeys []string, from, to time.Time) ([]WorkloadEnergyBucket, error) {
	want := make(map[string]bool, len(instanceKeys))
	for _, k := range instanceKeys {
		if k != "" {
			want[k] = true
		}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]WorkloadEnergyBucket, 0)
	for _, b := range m.workloadEnergy {
		if want[b.InstanceKey] && !b.BucketStart.Before(from) && b.BucketStart.Before(to) {
			out = append(out, b)
		}
	}
	sortWorkloadEnergy(out)
	return out, nil
}
