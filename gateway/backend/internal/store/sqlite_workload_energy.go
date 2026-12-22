// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"fmt"
	"op-ai-gateway/internal/routing"
	"time"
)

const workloadEnergyColumns = `container_id, instance_key, container_name, server_id, server_name, bucket_start,
	cpu_seconds, host_busy_seconds, energy_wh, energy_marginal_wh, energy_source`

// AddWorkloadEnergyCPU upserts the bucket (container, instance key, UTC minute): the CPU and
// host busy seconds add to what is stored, and the bucket is (re)opened
// unpriced so it is priced over its new totals. Names already stored win over
// the new ones (they were copied at the first write).
func (s *SQLStore) AddWorkloadEnergyCPU(ctx context.Context, b routing.WorkloadEnergyBucket) error {
	_, err := s.exec(ctx, `insert into workload_container_energy (`+workloadEnergyColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, 0, 0, '')
		on conflict (container_id, instance_key, bucket_start) do update set
			cpu_seconds = workload_container_energy.cpu_seconds + excluded.cpu_seconds,
			host_busy_seconds = workload_container_energy.host_busy_seconds + excluded.host_busy_seconds,
			container_name = coalesce(workload_container_energy.container_name, excluded.container_name),
			server_name = coalesce(workload_container_energy.server_name, excluded.server_name),
			energy_wh = 0, energy_marginal_wh = 0, energy_source = ''`,
		b.ContainerID, b.InstanceKey, nullString(b.ContainerName), b.ServerID, nullString(b.ServerName),
		b.BucketStart.UTC().Truncate(time.Minute), b.CPUSeconds, b.HostBusySeconds)
	if err != nil {
		return fmt.Errorf("add workload energy cpu: %w", err)
	}
	return nil
}

// UnpricedWorkloadEnergyBuckets returns the buckets with an empty source whose
// start lies in [notBefore, notAfter], oldest first, then by container id and
// instance key.
func (s *SQLStore) UnpricedWorkloadEnergyBuckets(ctx context.Context, notBefore, notAfter time.Time, limit int) ([]routing.WorkloadEnergyBucket, error) {
	if limit <= 0 {
		limit = routing.DefaultWorkloadEnergyBatch
	}
	return s.listWorkloadEnergy(ctx, `select `+workloadEnergyColumns+` from workload_container_energy
		where energy_source = '' and bucket_start >= ? and bucket_start <= ?
		order by bucket_start, container_id, instance_key
		limit ?`, notBefore, notAfter, limit)
}

// UnpricedWorkloadEnergyBucketsAfter pages the unpriced buckets by
// (bucket_start, container_id, instance_key), strictly after the given triple,
// up to notAfter.
func (s *SQLStore) UnpricedWorkloadEnergyBucketsAfter(ctx context.Context, afterStart time.Time, afterContainerID, afterInstanceKey string, notAfter time.Time, limit int) ([]routing.WorkloadEnergyBucket, error) {
	if limit <= 0 {
		limit = routing.DefaultWorkloadEnergyBatch
	}
	return s.listWorkloadEnergy(ctx, `select `+workloadEnergyColumns+` from workload_container_energy
		where energy_source = '' and bucket_start >= ? and bucket_start <= ?
			and (bucket_start > ? or container_id > ? or (container_id = ? and instance_key > ?))
		order by bucket_start, container_id, instance_key
		limit ?`, afterStart, notAfter, afterStart, afterContainerID, afterContainerID, afterInstanceKey, limit)
}

// PriceWorkloadEnergyBucket stamps one bucket's energy and source; an unknown
// bucket is a no-op.
func (s *SQLStore) PriceWorkloadEnergyBucket(ctx context.Context, containerID, instanceKey string, bucketStart time.Time, wh, marginalWh float64, source string) error {
	_, err := s.exec(ctx, `update workload_container_energy
		set energy_wh = ?, energy_marginal_wh = ?, energy_source = ?
		where container_id = ? and instance_key = ? and bucket_start = ?`,
		wh, marginalWh, source, containerID, instanceKey, bucketStart.UTC().Truncate(time.Minute))
	if err != nil {
		return fmt.Errorf("price workload energy bucket: %w", err)
	}
	return nil
}

// WorkloadEnergyBuckets lists a server's buckets starting in [from, to).
func (s *SQLStore) WorkloadEnergyBuckets(ctx context.Context, serverID string, from, to time.Time) ([]routing.WorkloadEnergyBucket, error) {
	return s.listWorkloadEnergy(ctx, `select `+workloadEnergyColumns+` from workload_container_energy
		where server_id = ? and bucket_start >= ? and bucket_start < ?
		order by bucket_start, container_id, instance_key`, serverID, from, to)
}

// WorkloadEnergyDaily sums a container's buckets starting in [from, to) per
// UTC day, the container's own buckets and every instance's together. The source rank (0 measured .. 3 not priced yet) picks the day's
// weakest source.
func (s *SQLStore) WorkloadEnergyDaily(ctx context.Context, containerID string, from, to time.Time) ([]routing.WorkloadEnergyBucket, error) {
	day := s.dl.localDayExpr("bucket_start", 0)
	rows, err := s.query(ctx, `select `+day+` as day, max(container_name), max(server_id), max(server_name),
			sum(cpu_seconds), sum(host_busy_seconds), sum(energy_wh), sum(energy_marginal_wh),
			max(case energy_source when 'measured' then 0 when 'estimated' then 1 when 'unpriced' then 2 else 3 end)
		from workload_container_energy
		where container_id = ? and bucket_start >= ? and bucket_start < ?
		group by `+day+`
		order by day`, containerID, from, to)
	if err != nil {
		return nil, fmt.Errorf("workload energy daily: %w", err)
	}
	defer rows.Close()
	sources := []string{routing.WorkloadEnergyMeasured, routing.WorkloadEnergyEstimated, routing.WorkloadEnergyUnpriced, ""}
	out := make([]routing.WorkloadEnergyBucket, 0)
	for rows.Next() {
		var dayText string
		var name, serverName sql.NullString
		var rank int
		b := routing.WorkloadEnergyBucket{ContainerID: containerID}
		if err := rows.Scan(&dayText, &name, &b.ServerID, &serverName, &b.CPUSeconds, &b.HostBusySeconds,
			&b.EnergyWh, &b.EnergyMarginalWh, &rank); err != nil {
			return nil, fmt.Errorf("scan workload energy day: %w", err)
		}
		start, err := time.ParseInLocation("2006-01-02", dayText, time.UTC)
		if err != nil {
			return nil, fmt.Errorf("parse workload energy day: %w", err)
		}
		if rank < 0 || rank >= len(sources) {
			rank = len(sources) - 1
		}
		b.BucketStart, b.ContainerName, b.ServerName, b.EnergySource = start, name.String, serverName.String, sources[rank]
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("workload energy daily: %w", err)
	}
	return out, nil
}

func (s *SQLStore) listWorkloadEnergy(ctx context.Context, q string, args ...any) ([]routing.WorkloadEnergyBucket, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list workload energy: %w", err)
	}
	defer rows.Close()
	out := make([]routing.WorkloadEnergyBucket, 0)
	for rows.Next() {
		var b routing.WorkloadEnergyBucket
		var name, serverName sql.NullString
		if err := rows.Scan(&b.ContainerID, &b.InstanceKey, &name, &b.ServerID, &serverName, &b.BucketStart,
			&b.CPUSeconds, &b.HostBusySeconds, &b.EnergyWh, &b.EnergyMarginalWh, &b.EnergySource); err != nil {
			return nil, fmt.Errorf("scan workload energy: %w", err)
		}
		b.ContainerName, b.ServerName, b.BucketStart = name.String, serverName.String, b.BucketStart.UTC()
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list workload energy: %w", err)
	}
	return out, nil
}

// WorkloadEnergyByInstances lists the buckets of the given instance keys
// starting in [from, to).
func (s *SQLStore) WorkloadEnergyByInstances(ctx context.Context, instanceKeys []string, from, to time.Time) ([]routing.WorkloadEnergyBucket, error) {
	keys := make([]string, 0, len(instanceKeys))
	for _, k := range instanceKeys {
		if k != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return []routing.WorkloadEnergyBucket{}, nil
	}
	ph, args := inList(keys)
	args = append(args, from, to)
	return s.listWorkloadEnergy(ctx, `select `+workloadEnergyColumns+` from workload_container_energy
		where instance_key in (`+ph+`) and bucket_start >= ? and bucket_start < ?
		order by bucket_start, container_id, instance_key`, args...)
}
