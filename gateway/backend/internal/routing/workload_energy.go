// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"time"
)

// Energy sources a container bucket is stamped with. A bucket still waiting
// for its price carries the empty source.
const (
	WorkloadEnergyMeasured  = "measured"
	WorkloadEnergyEstimated = "estimated"
	WorkloadEnergyUnpriced  = "unpriced"
)

// WorkloadEnergyBucket is one container's (or, with InstanceKey, one of its
// per-user or per-session instances') CPU time and energy in one UTC minute
// (BucketStart), or, from WorkloadEnergyDaily, in one UTC day (the sum of the
// container's own and all its instances' buckets, InstanceKey empty).
// ContainerName and ServerName are copied at the bucket's first write, so the
// history keeps its labels after the definition is deleted. HostBusySeconds
// is the host's busy CPU time over the same intervals as CPUSeconds: the
// divisor of the container's share of the host's power.
type WorkloadEnergyBucket struct {
	ContainerID string
	// InstanceKey is the router instance key of the bucket; empty for the
	// container itself.
	InstanceKey      string
	ContainerName    string
	ServerID         string
	ServerName       string
	BucketStart      time.Time
	CPUSeconds       float64
	HostBusySeconds  float64
	EnergyWh         float64
	EnergyMarginalWh float64
	EnergySource     string
}

// WorkloadEnergyStore persists the per-minute container CPU buckets and their
// priced energy (workload_container_energy).
type WorkloadEnergyStore interface {
	// AddWorkloadEnergyCPU adds b's CPUSeconds and HostBusySeconds into the
	// bucket (b.ContainerID, b.BucketStart truncated to the UTC minute),
	// creating it with b's names and server. The bucket is addressed by
	// (b.ContainerID, b.InstanceKey, minute). The bucket is left unpriced
	// (empty source, 0 Wh): an add to an already priced bucket reopens it, so
	// it is priced again over its new totals. Names already stored are kept.
	AddWorkloadEnergyCPU(ctx context.Context, b WorkloadEnergyBucket) error
	// UnpricedWorkloadEnergyBuckets returns the unpriced buckets whose start
	// lies in [notBefore, notAfter] (both inclusive), oldest first (then by
	// container id), at most limit (a non-positive limit means 500).
	UnpricedWorkloadEnergyBuckets(ctx context.Context, notBefore, notAfter time.Time, limit int) ([]WorkloadEnergyBucket, error)
	// UnpricedWorkloadEnergyBucketsAfter is the paging form of
	// UnpricedWorkloadEnergyBuckets: the unpriced buckets strictly after
	// (afterStart, afterContainerID, afterInstanceKey) in (start, container id,
	// instance key) order whose start is at most notAfter, at most limit (a
	// non-positive limit means 500). Empty afterContainerID and afterInstanceKey
	// include the buckets at afterStart.
	UnpricedWorkloadEnergyBucketsAfter(ctx context.Context, afterStart time.Time, afterContainerID, afterInstanceKey string, notAfter time.Time, limit int) ([]WorkloadEnergyBucket, error)
	// PriceWorkloadEnergyBucket stamps one bucket's energy and source (the
	// container's own bucket for an empty instanceKey); an unknown bucket is a
	// no-op.
	PriceWorkloadEnergyBucket(ctx context.Context, containerID, instanceKey string, bucketStart time.Time, wh, marginalWh float64, source string) error
	// WorkloadEnergyBuckets lists a server's buckets starting in [from, to),
	// ordered by start, container id, then instance key; never nil.
	WorkloadEnergyBuckets(ctx context.Context, serverID string, from, to time.Time) ([]WorkloadEnergyBucket, error)
	// WorkloadEnergyDaily sums a container's buckets (its own and every
	// instance's) starting in [from, to) per UTC day, oldest first; never nil. BucketStart is the day's start,
	// EnergySource the weakest of the day (measured, estimated, unpriced,
	// then the empty source of a bucket not priced yet).
	WorkloadEnergyDaily(ctx context.Context, containerID string, from, to time.Time) ([]WorkloadEnergyBucket, error)
	// WorkloadEnergyByInstances lists the buckets of the given instance keys
	// (never the container's own, empty key) starting in [from, to), ordered
	// by start, container id, then instance key; never nil. The caller cuts
	// each key's own window out of the span.
	WorkloadEnergyByInstances(ctx context.Context, instanceKeys []string, from, to time.Time) ([]WorkloadEnergyBucket, error)
}

// DefaultWorkloadEnergyBatch is UnpricedWorkloadEnergyBuckets' limit when the
// caller passes none.
const DefaultWorkloadEnergyBatch = 500

// workloadEnergySourceRank orders the stamped sources from strongest to
// weakest; the empty source (not priced yet) ranks weakest of all.
var workloadEnergySourceRank = map[string]int{
	WorkloadEnergyMeasured:  0,
	WorkloadEnergyEstimated: 1,
	WorkloadEnergyUnpriced:  2,
	"":                      3,
}

// WeakerWorkloadEnergySource returns the weaker of two bucket sources.
func WeakerWorkloadEnergySource(a, b string) string {
	if workloadEnergySourceRank[b] > workloadEnergySourceRank[a] {
		return b
	}
	return a
}
