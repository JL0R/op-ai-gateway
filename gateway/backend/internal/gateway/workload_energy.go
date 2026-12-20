// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"sort"
	"sync"
	"time"
)

const (
	// workloadCPUMaxGap is the longest interval between two counter readings
	// that still counts as one series; a longer gap attributes nothing.
	workloadCPUMaxGap = 5 * time.Minute
	// workloadEnergyBatchLimit is one page of unpriced container buckets.
	workloadEnergyBatchLimit = routing.DefaultWorkloadEnergyBatch
	// workloadEnergyPagesPerPass bounds how many pages of the backfill window
	// one reconciler pass prices; the walk resumes where it stopped
	// (workloadEnergyCursor), so unpriceable buckets kept for a retry never
	// starve newer ones.
	workloadEnergyPagesPerPass = 2
	// workloadContainerRunning is the agent state whose idle intervals still
	// carry the host's busy time (the divisor of the container's share).
	workloadContainerRunning = "running"
	// workloadPendingMaxAge caps how far back a server's buckets are kept in
	// memory while their writes keep failing: older ones are dropped.
	workloadPendingMaxAge = 24 * time.Hour
	// workloadWriteWarnEvery limits the persistent write-failure warning to
	// one per server and interval.
	workloadWriteWarnEvery = time.Minute
)

// workloadCPUDelta is CPU time a container used in one UTC minute, with the
// host's busy CPU time over the same interval.
type workloadCPUDelta struct {
	ContainerID string
	// InstanceKey is the instance the CPU time belongs to; empty for the
	// container itself.
	InstanceKey     string
	BucketStart     time.Time
	CPUSeconds      float64
	HostBusySeconds float64
}

// workloadReadingKey names one counter series: a container (empty instance
// key) or one instance of it.
type workloadReadingKey struct {
	containerID string
	instanceKey string
}

// workloadCPUReading is a container's (or instance's) last cumulative CPU
// reading, plus its definition's name once looked up (named) for the current
// series.
type workloadCPUReading struct {
	dockerID string
	cpuNanos uint64
	at       time.Time
	name     string
	named    bool
}

// workloadCPUServer is one server's last host busy reading (hostAt zero = none
// yet) and its containers' last readings.
type workloadCPUServer struct {
	hostBusy   uint64
	hostAt     time.Time
	containers map[workloadReadingKey]*workloadCPUReading
}

// workloadCPUAccumulator turns the agents' cumulative container and host CPU
// counters into per-minute deltas, and sums each (container, minute) in
// memory until the minute is closed (pending), so a bucket costs one store
// write per container and minute instead of one per sample. Its state lives
// in memory only: after a gateway restart the first reading of every counter
// starts a new series, and the minutes still open (not yet written) are lost
// -- at most the last minute of each running container. The zero value is
// ready to use.
type workloadCPUAccumulator struct {
	mu      sync.Mutex
	servers map[string]*workloadCPUServer
	pending map[workloadPendingKey]*routing.WorkloadEnergyBucket
	// warned is when each server's write failure was last warned about.
	warned map[string]time.Time
}

// workloadPendingKey is one open bucket: a container's (or one instance's) UTC
// minute (Unix seconds) on a server.
type workloadPendingKey struct {
	serverID    string
	containerID string
	instanceKey string
	minute      int64
}

// counterDelta is the seconds a cumulative nanosecond counter grew from
// (prev, prevAt) to (cur, at). A counter that went backwards (a reset), a
// reading not after the last one, or a gap over workloadCPUMaxGap is no delta.
func counterDelta(prev, cur uint64, prevAt, at time.Time) (float64, bool) {
	if cur < prev || !at.After(prevAt) || at.Sub(prevAt) > workloadCPUMaxGap {
		return 0, false
	}
	return float64(cur-prev) / float64(time.Second), true
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// overlapSeconds is the length of [a, b) ∩ [c, d) in seconds.
func overlapSeconds(a, b, c, d time.Time) float64 {
	from, to := maxTime(a, c), minTime(b, d)
	if !to.After(from) {
		return 0
	}
	return to.Sub(from).Seconds()
}

// observe records one sample's workload block for serverID at time at and
// returns the deltas since the previous one. A container's delta needs the
// same Docker id as before, a counter that did not go backwards and a gap of
// at most workloadCPUMaxGap; a new Docker id, a smaller counter or a longer
// gap starts a new series. A reading not after the stored one (out of order,
// or a clock step back) is dropped and leaves the stored reading as it is,
// except that a new Docker id still starts the new container's series.
//
// CPU time counts only where the host's busy time is known over the same
// span: each container delta is clipped to the host counter's own interval
// (no host delta, no container delta), so the share is never inflated by a
// missing divisor. A delta over several minutes is split by time proportion.
// An idle running container still gets its pieces, so its buckets carry the
// host's busy time it shared. A nil block forgets the server.
func (a *workloadCPUAccumulator) observe(serverID string, caps *portal.WorkloadCaps, at time.Time) []workloadCPUDelta {
	a.mu.Lock()
	defer a.mu.Unlock()
	if caps == nil {
		delete(a.servers, serverID)
		return nil
	}
	st := a.serverLocked(serverID)
	at = at.UTC()
	host := st.advanceHost(caps.HostCPUBusyNanos, at)

	seen := make(map[workloadReadingKey]bool, len(caps.Containers))
	var out []workloadCPUDelta
	for _, c := range caps.Containers {
		if c.DockerID != "" && c.CPUNanos != 0 { // no series without a Docker id and a reading
			seen[workloadReadingKey{containerID: c.ID}] = true
			out = append(out, st.advanceContainer(c, at, host)...)
		}
		// An agent or per-user parent runs no container of its own (no
		// reading); its instances are the series, counted exactly once here.
		for _, inst := range c.Instances {
			if inst.CPUNanos == 0 {
				continue
			}
			seen[workloadReadingKey{containerID: c.ID, instanceKey: inst.Key}] = true
			out = append(out, st.advanceInstance(c.ID, inst, at, host)...)
		}
	}
	for key := range st.containers {
		if !seen[key] {
			delete(st.containers, key)
		}
	}
	return out
}

// serverLocked is the state of serverID, created on first use. a.mu is held.
func (a *workloadCPUAccumulator) serverLocked(serverID string) *workloadCPUServer {
	if a.servers == nil {
		a.servers = map[string]*workloadCPUServer{}
	}
	st := a.servers[serverID]
	if st == nil {
		st = &workloadCPUServer{containers: map[workloadReadingKey]*workloadCPUReading{}}
		a.servers[serverID] = st
	}
	return st
}

// workloadHostRate is the host's busy rate (busy seconds per second) over its
// own interval [from, now); ok is false without a usable delta.
type workloadHostRate struct {
	rate float64
	from time.Time
	ok   bool
}

// advanceHost stores the host's busy reading taken at at and returns its rate
// since the stored one. The host's busy time is a rate over its own interval,
// read back over each container's interval. 0 is "no reading": the last one
// stays; so does it for a reading not after the stored one.
func (st *workloadCPUServer) advanceHost(busyNanos uint64, at time.Time) workloadHostRate {
	var host workloadHostRate
	if busyNanos == 0 || (!st.hostAt.IsZero() && !at.After(st.hostAt)) {
		return host
	}
	if !st.hostAt.IsZero() {
		var busy float64
		if busy, host.ok = counterDelta(st.hostBusy, busyNanos, st.hostAt, at); host.ok {
			host.from = st.hostAt
			host.rate = busy / at.Sub(host.from).Seconds()
		}
	}
	st.hostBusy, st.hostAt = busyNanos, at
	return host
}

// advanceContainer stores one container's CPU reading taken at at and
// returns its per-minute deltas since the stored one in the same series
// (none for a new series, an out-of-order reading or without a host rate).
func (st *workloadCPUServer) advanceContainer(c portal.WorkloadContainerStatus, at time.Time, host workloadHostRate) []workloadCPUDelta {
	return st.advance(workloadReadingKey{containerID: c.ID}, c.DockerID, c.State, c.CPUNanos, at, host)
}

// advanceInstance is advanceContainer for one instance of container id. An
// instance has no Docker id of its own in the sample: a restart shows as a
// counter that went backwards, which starts a new series.
func (st *workloadCPUServer) advanceInstance(id string, inst portal.WorkloadInstanceStatus, at time.Time, host workloadHostRate) []workloadCPUDelta {
	return st.advance(workloadReadingKey{containerID: id, instanceKey: inst.Key}, "", inst.State, inst.CPUNanos, at, host)
}

func (st *workloadCPUServer) advance(key workloadReadingKey, dockerID, state string, cpuNanos uint64, at time.Time, host workloadHostRate) []workloadCPUDelta {
	prev := st.containers[key]
	if prev != nil && prev.dockerID == dockerID && !at.After(prev.at) {
		return nil // out of order: keep the newer reading
	}
	cur := &workloadCPUReading{dockerID: dockerID, cpuNanos: cpuNanos, at: at}
	st.containers[key] = cur
	if prev == nil || prev.dockerID != dockerID {
		return nil
	}
	cur.name, cur.named = prev.name, prev.named
	cpu, ok := counterDelta(prev.cpuNanos, cpuNanos, prev.at, at)
	if !ok || !host.ok {
		return nil
	}
	cpuRate := cpu / at.Sub(prev.at).Seconds()
	from := maxTime(prev.at, host.from) // the span both counters cover
	return splitWorkloadCPU(key, state, from, at, cpuRate, host.rate)
}

// splitWorkloadCPU splits a container's CPU and the host's busy rate over
// [from, at) into per-minute pieces by time proportion. A piece without CPU
// time is kept only for a running container while the host was busy.
func splitWorkloadCPU(key workloadReadingKey, state string, from, at time.Time, cpuRate, hostRate float64) []workloadCPUDelta {
	var out []workloadCPUDelta
	for m := from.Truncate(time.Minute); m.Before(at); m = m.Add(time.Minute) {
		pieceS := overlapSeconds(from, at, m, m.Add(time.Minute))
		if pieceS <= 0 {
			continue
		}
		d := workloadCPUDelta{ContainerID: key.containerID, InstanceKey: key.instanceKey, BucketStart: m, CPUSeconds: cpuRate * pieceS, HostBusySeconds: hostRate * pieceS}
		if d.CPUSeconds > 0 || (d.HostBusySeconds > 0 && state == workloadContainerRunning) {
			out = append(out, d)
		}
	}
	return out
}

// name returns the cached definition name of a container in its current
// series, if one was looked up.
func (a *workloadCPUAccumulator) name(serverID string, key workloadReadingKey) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st := a.servers[serverID]; st != nil {
		if r := st.containers[key]; r != nil && r.named {
			return r.name, true
		}
	}
	return "", false
}

// rememberName caches a container's definition name for its current series.
func (a *workloadCPUAccumulator) rememberName(serverID string, key workloadReadingKey, name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st := a.servers[serverID]; st != nil {
		if r := st.containers[key]; r != nil {
			r.name, r.named = name, true
		}
	}
}

// addPending adds b's seconds into its open bucket, keeping the names of the
// first add that had them.
func (a *workloadCPUAccumulator) addPending(b routing.WorkloadEnergyBucket) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pending == nil {
		a.pending = map[workloadPendingKey]*routing.WorkloadEnergyBucket{}
	}
	key := workloadPendingKey{serverID: b.ServerID, containerID: b.ContainerID, instanceKey: b.InstanceKey, minute: b.BucketStart.Unix()}
	cur := a.pending[key]
	if cur == nil {
		cp := b
		a.pending[key] = &cp
		return
	}
	cur.CPUSeconds += b.CPUSeconds
	cur.HostBusySeconds += b.HostBusySeconds
	if cur.ContainerName == "" {
		cur.ContainerName = b.ContainerName
	}
	if cur.ServerName == "" {
		cur.ServerName = b.ServerName
	}
}

// takeClosed removes and returns the open buckets whose minute ended at or
// before until, of serverID or, for "", of every server; ordered by minute,
// server, container and instance key.
func (a *workloadCPUAccumulator) takeClosed(serverID string, until time.Time) []routing.WorkloadEnergyBucket {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []routing.WorkloadEnergyBucket
	for key, b := range a.pending {
		if (serverID != "" && key.serverID != serverID) || b.BucketStart.Add(time.Minute).After(until) {
			continue
		}
		out = append(out, *b)
		delete(a.pending, key)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].BucketStart.Equal(out[j].BucketStart) {
			return out[i].BucketStart.Before(out[j].BucketStart)
		}
		if out[i].ServerID != out[j].ServerID {
			return out[i].ServerID < out[j].ServerID
		}
		if out[i].ContainerID != out[j].ContainerID {
			return out[i].ContainerID < out[j].ContainerID
		}
		return out[i].InstanceKey < out[j].InstanceKey
	})
	return out
}

// noteWorkloadCPU feeds one telemetry sample's workload block into the
// accumulator, sums every resulting delta into its open bucket, and writes the
// server's buckets whose minute this sample has passed. A bucket copies the
// definition's and the server's names at its first write, so the history
// keeps them after a delete.
func (s *Server) noteWorkloadCPU(ctx context.Context, server routing.AIServer, caps *portal.WorkloadCaps, at time.Time) {
	if s.Routes == nil {
		return
	}
	for _, d := range s.workloadCPU.observe(server.ID, caps, at) {
		s.workloadCPU.addPending(routing.WorkloadEnergyBucket{
			ContainerID: d.ContainerID, InstanceKey: d.InstanceKey,
			ContainerName: s.workloadContainerName(ctx, server.ID, workloadReadingKey{containerID: d.ContainerID, instanceKey: d.InstanceKey}),
			ServerID:      server.ID, ServerName: server.Name, BucketStart: d.BucketStart,
			CPUSeconds: d.CPUSeconds, HostBusySeconds: d.HostBusySeconds,
		})
	}
	s.flushWorkloadCPU(ctx, server.ID, at.UTC())
}

// flushWorkloadCPU writes the open buckets of serverID ("" = every server)
// whose minute ended at or before until. A failed write puts the bucket back
// for the next flush (the other buckets still land) and warns, at most once a
// minute per server; while writes keep failing a server keeps at most
// workloadPendingMaxAge of minutes, the oldest dropped with a warning.
func (s *Server) flushWorkloadCPU(ctx context.Context, serverID string, until time.Time) {
	failed := map[string]error{}
	for _, b := range s.workloadCPU.takeClosed(serverID, until) {
		if err := s.Routes.AddWorkloadEnergyCPU(ctx, b); err != nil {
			s.workloadCPU.addPending(b)
			failed[b.ServerID] = err
		}
	}
	now := time.Now()
	for id, err := range failed {
		dropped := s.workloadCPU.capPending(id)
		if s.workloadCPU.warnDue(id, now) {
			slog.Warn("workload energy: bucket writes failing; kept for retry", "server_id", id, "dropped_buckets", dropped, "err", err)
		}
	}
}

// capPending drops serverID's open buckets more than workloadPendingMaxAge
// before its newest one and returns how many.
func (a *workloadCPUAccumulator) capPending(serverID string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	var newest time.Time
	for key, b := range a.pending {
		if key.serverID == serverID && b.BucketStart.After(newest) {
			newest = b.BucketStart
		}
	}
	dropped := 0
	for key, b := range a.pending {
		if key.serverID == serverID && newest.Sub(b.BucketStart) > workloadPendingMaxAge {
			delete(a.pending, key)
			dropped++
		}
	}
	return dropped
}

// pendingSpan is serverID's oldest and newest open minute and the number of
// open buckets.
func (a *workloadCPUAccumulator) pendingSpan(serverID string) (oldest, newest time.Time, n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, b := range a.pending {
		if key.serverID != serverID {
			continue
		}
		if n == 0 || b.BucketStart.Before(oldest) {
			oldest = b.BucketStart
		}
		if b.BucketStart.After(newest) {
			newest = b.BucketStart
		}
		n++
	}
	return oldest, newest, n
}

// active reports whether serverID has container activity that can still
// produce or change a bucket: a container with a counter reading (its next
// reading attributes CPU time back to the previous one, up to
// workloadCPUMaxGap ago) or an open bucket not written yet. Without either,
// no bucket of a past minute can appear for the server: a new series starts
// with no delta.
func (a *workloadCPUAccumulator) active(serverID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st := a.servers[serverID]; st != nil && len(st.containers) > 0 {
		return true
	}
	for key := range a.pending {
		if key.serverID == serverID {
			return true
		}
	}
	return false
}

// warnDue reports whether serverID's write-failure warning is due at now (at
// most once per workloadWriteWarnEvery), and records it when it is.
func (a *workloadCPUAccumulator) warnDue(serverID string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if last, ok := a.warned[serverID]; ok && now.Sub(last) < workloadWriteWarnEvery {
		return false
	}
	if a.warned == nil {
		a.warned = map[string]time.Time{}
	}
	a.warned[serverID] = now
	return true
}

// workloadContainerName is the definition's name, looked up once per series.
// A deleted definition caches the empty name (the bucket's stored name is
// kept); a failed lookup is retried with the next delta.
func (s *Server) workloadContainerName(ctx context.Context, serverID string, key workloadReadingKey) string {
	if name, ok := s.workloadCPU.name(serverID, key); ok {
		return name
	}
	c, err := s.Routes.WorkloadContainer(ctx, key.containerID)
	switch {
	case err == nil:
		s.workloadCPU.rememberName(serverID, key, c.Name)
		return c.Name
	case errors.Is(err, store.ErrNotFound):
		s.workloadCPU.rememberName(serverID, key, "")
	default:
		slog.Debug("workload energy: container lookup failed", "container_id", key.containerID, "err", err)
	}
	return ""
}

// workloadEnergyShare is the container's share of the host's power in a
// bucket: its CPU seconds over the host's busy seconds, clamped to [0, 1], and
// 0 when the host was not busy (or a value is not a number).
func workloadEnergyShare(b routing.WorkloadEnergyBucket) float64 {
	if !positiveFinite(b.HostBusySeconds) || math.IsNaN(b.CPUSeconds) || b.CPUSeconds <= 0 {
		return 0
	}
	return math.Min(1, b.CPUSeconds/b.HostBusySeconds)
}

// workloadPowerBasis reads one kind of CPU power from a sample: the CPU
// package watts or the system watts; ok is false when the sample lacks it.
type workloadPowerBasis func(routing.TelemetrySample) (float64, bool)

func validWatts(p *float64) (float64, bool) {
	if p == nil {
		return 0, false
	}
	if v := *p; v > 0 && !math.IsInf(v, 0) {
		return v, true
	}
	return 0, false
}

func cpuPackageWatts(s routing.TelemetrySample) (float64, bool) { return validWatts(s.CPUPowerW) }
func systemWatts(s routing.TelemetrySample) (float64, bool)     { return validWatts(s.SystemPowerW) }

// coveringSamples returns the samples of sorted whose step falls into
// [start, end): the last one at or before start (or the first one, which
// buildPowerSteps extends back), and every one before end.
func coveringSamples(start, end time.Time, sorted []routing.TelemetrySample) []routing.TelemetrySample {
	first := 0
	for i, smp := range sorted {
		if !smp.ReportedAt.After(start) {
			first = i
		}
	}
	last := first
	for i := first; i < len(sorted); i++ {
		if sorted[i].ReportedAt.Before(end) {
			last = i
		}
	}
	return sorted[first : last+1]
}

// measuredWorkloadWh integrates the host's CPU energy over [start, end) on
// one basis for the whole bucket, never mixed: the CPU package watts when
// every sample covering the minute has them, else the system watts when
// every one has those. A sample with neither reading is a hole in the
// coverage (not 0 W) and is left out before the Tier 1 rule
// (tier1CoverageOK, maxSampleGap) is checked. It also integrates the marginal
// energy on the AI engine's basis: max(0, serverPowerW − idleW), with the
// PUE-scaled whole-server power of buildPowerSteps and the idle draw as it is
// (already PUE-scaled where it is observed, as integrateSteps takes it). ok is
// false when no basis covers the minute with a positive reading.
func measuredWorkloadWh(start, end time.Time, samples []routing.TelemetrySample, pue, idleW float64) (hostWh, hostMarginalWh float64, ok bool) {
	readable := readableWorkloadSamples(samples)
	if len(readable) == 0 || !tier1CoverageOK(start, end, readable) {
		return 0, 0, false
	}
	basis := workloadBasisFor(coveringSamples(start, end, readable))
	if basis == nil {
		return 0, 0, false
	}
	for _, st := range buildPowerStepsWith(start, end, readable, func(smp routing.TelemetrySample) float64 {
		w, _ := basis(smp)
		return w * pue
	}) {
		if st.watts > 0 {
			ok = true
		}
		hostWh += st.watts * st.to.Sub(st.from).Seconds() / 3600
	}
	if !ok {
		return 0, 0, false
	}
	for _, st := range buildPowerSteps(start, end, readable, pue) {
		hostMarginalWh += math.Max(0, st.watts-idleW) * st.to.Sub(st.from).Seconds() / 3600
	}
	return hostWh, hostMarginalWh, true
}

// readableWorkloadSamples is samples with a CPU package or a system watts
// reading, sorted by ReportedAt: a sample with neither is a hole.
func readableWorkloadSamples(samples []routing.TelemetrySample) []routing.TelemetrySample {
	readable := make([]routing.TelemetrySample, 0, len(samples))
	for _, smp := range samples {
		_, hasCPU := cpuPackageWatts(smp)
		_, hasSystem := systemWatts(smp)
		if hasCPU || hasSystem {
			readable = append(readable, smp)
		}
	}
	sort.Slice(readable, func(i, j int) bool { return readable[i].ReportedAt.Before(readable[j].ReportedAt) })
	return readable
}

// workloadBasisFor is the first basis (CPU package watts, then system watts)
// every covering sample has; nil when neither covers them all.
func workloadBasisFor(covering []routing.TelemetrySample) workloadPowerBasis {
	for _, candidate := range []workloadPowerBasis{cpuPackageWatts, systemWatts} {
		if samplesHaveBasis(covering, candidate) {
			return candidate
		}
	}
	return nil
}

// samplesHaveBasis reports whether every sample has a basis reading.
func samplesHaveBasis(samples []routing.TelemetrySample, basis workloadPowerBasis) bool {
	for _, smp := range samples {
		if _, has := basis(smp); !has {
			return false
		}
	}
	return true
}

// priceWorkloadEnergyBucket prices one minute bucket. share is the
// container's CPU seconds over the host's busy seconds (workloadEnergyShare).
//
//   - measured: share × the integral of PUE × CPU package watts (else system
//     watts, one basis per bucket) over the minute, when the samples cover it
//     (maxSampleGap; a sample with neither reading is a hole);
//   - estimated: share × EstimatedWatts × PUE × 60 s;
//   - otherwise unpriced with 0 Wh; the caller decides whether to stamp it.
//
// The marginal figure is on the AI engine's basis, so the two stay comparable
// when the AI side subtracts container energy: measured, share × the integral
// of max(0, PUE-scaled whole-server power (serverPowerW) − idleW); estimated,
// share × max(0, EstimatedWatts × PUE − idleW) × 60 s. idleW is not
// multiplied by the PUE again: the emergent idle is observed PUE-scaled. The
// marginal figure is clamped to [0, total]. The PUE is cfg's, else sysPue,
// else 1 (effectivePue).
func priceWorkloadEnergyBucket(b routing.WorkloadEnergyBucket, samples []routing.TelemetrySample, cfg ServerEnergyConfig, idleW, sysPue float64) (wh, marginal float64, source string) {
	share := workloadEnergyShare(b)
	pue := effectivePue(cfg, sysPue)
	start := b.BucketStart
	end := start.Add(time.Minute)
	minuteH := time.Minute.Hours()
	idleW = sanitizeWatts(idleW)
	if hostWh, hostMarginalWh, ok := measuredWorkloadWh(start, end, samples, pue, idleW); ok {
		wh = cleanNonNeg(share * hostWh)
		return wh, math.Min(wh, cleanNonNeg(share*hostMarginalWh)), routing.WorkloadEnergyMeasured
	}
	if v := cfg.EstimatedWatts; v > 0 && !math.IsInf(v, 0) {
		wh = cleanNonNeg(share * v * pue * minuteH)
		return wh, math.Min(wh, cleanNonNeg(share*math.Max(0, v*pue-idleW)*minuteH)), routing.WorkloadEnergyEstimated
	}
	return 0, 0, routing.WorkloadEnergyUnpriced
}

// workloadEnergyCursor is where the next pass resumes walking the unpriced
// buckets inside the backfill window: after the bucket (start, containerID,
// instanceKey).
// The zero value restarts at the window's start.
type workloadEnergyCursor struct {
	mu          sync.Mutex
	start       time.Time
	containerID string
	instanceKey string
}

func (c *workloadEnergyCursor) get() (time.Time, string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.start, c.containerID, c.instanceKey
}

func (c *workloadEnergyCursor) set(start time.Time, containerID, instanceKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.start, c.containerID, c.instanceKey = start, containerID, instanceKey
}

// reconcileWorkloadEnergy prices the container buckets whose minute ended at
// least settle ago. It first writes the open buckets of every server whose
// minute ended at least settle ago, so a server that stopped reporting leaves
// nothing stranded in memory while one still reporting gets its late samples
// into the same single write. A bucket inside the backfill window that no tier
// can price keeps its empty source, so it is priced when telemetry or an
// EstimatedWatts appears later; once the window has passed it is stamped
// unpriced (0 Wh). A bucket of a deleted server is stamped unpriced at once.
//
// The window is walked in (minute, container id) order, at most
// workloadEnergyPagesPerPass pages per pass, resuming after the last bucket
// the previous pass read and starting over after the newest: retried buckets
// cost a bounded amount per pass and never keep another bucket, in a later
// minute or later in the same minute, from being priced.
func (s *Server) reconcileWorkloadEnergy(ctx context.Context, now time.Time, settle, backfill time.Duration) {
	s.flushWorkloadCPU(ctx, "", now.Add(-settle))
	notAfter := now.Add(-settle).Add(-time.Minute)
	notBefore := now.Add(-backfill)
	p := &workloadPricer{s: s, servers: map[string]workloadPricerServer{}, samples: map[workloadSamplesKey][]routing.TelemetrySample{}}

	expired, err := s.Routes.UnpricedWorkloadEnergyBuckets(ctx, time.Time{}, notBefore.Add(-time.Nanosecond), workloadEnergyBatchLimit)
	if err != nil {
		slog.Debug("workload energy: list expired buckets failed", "err", err)
	}
	for _, b := range expired {
		p.price(ctx, b, true)
	}

	after, afterID, afterKey := s.workloadEnergyCursor.get()
	if after.Before(notBefore) {
		after, afterID, afterKey = notBefore, "", ""
	}
	for page := 0; page < workloadEnergyPagesPerPass; page++ {
		rows, err := s.Routes.UnpricedWorkloadEnergyBucketsAfter(ctx, after, afterID, afterKey, notAfter, workloadEnergyBatchLimit)
		if err != nil {
			slog.Debug("workload energy: list unpriced buckets failed", "err", err)
			break
		}
		for _, b := range rows {
			p.price(ctx, b, false)
		}
		if len(rows) < workloadEnergyBatchLimit {
			after, afterID, afterKey = time.Time{}, "", ""
			break
		}
		last := rows[len(rows)-1]
		after, afterID, afterKey = last.BucketStart, last.ContainerID, last.InstanceKey
	}
	s.workloadEnergyCursor.set(after, afterID, afterKey)
}

type workloadSamplesKey struct {
	serverID string
	minute   int64
}

type workloadPricerServer struct {
	cfg   ServerEnergyConfig
	idleW float64
	gone  bool
	err   error
}

// workloadPricer prices one pass's buckets, reading each server and each
// (server, minute) of telemetry once.
type workloadPricer struct {
	s         *Server
	sysPue    float64
	sysPueSet bool
	servers   map[string]workloadPricerServer
	samples   map[workloadSamplesKey][]routing.TelemetrySample
}

func (p *workloadPricer) server(ctx context.Context, id string) workloadPricerServer {
	if srv, ok := p.servers[id]; ok {
		return srv
	}
	var out workloadPricerServer
	server, err := p.s.Routes.AIServerByID(ctx, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		out.gone = true
	case err != nil:
		out.err = err
	default:
		if !p.sysPueSet {
			p.sysPue, p.sysPueSet = p.s.systemEnergyDefaultPue(ctx), true
		}
		out.cfg, out.idleW = p.s.serverEnergyBasis(server, p.sysPue)
	}
	p.servers[id] = out
	return out
}

// price prices one bucket and stamps it, except an unpriceable one inside the
// window (expired false), which keeps its empty source for a later retry. A
// lookup error leaves the bucket for the next pass.
func (p *workloadPricer) price(ctx context.Context, b routing.WorkloadEnergyBucket, expired bool) {
	srv := p.server(ctx, b.ServerID)
	if srv.err != nil {
		slog.Debug("workload energy: server lookup failed", "server_id", b.ServerID, "err", srv.err)
		return
	}
	wh, marginal, source := 0.0, 0.0, routing.WorkloadEnergyUnpriced
	if !srv.gone {
		key := workloadSamplesKey{serverID: b.ServerID, minute: b.BucketStart.Unix()}
		samples, ok := p.samples[key]
		if !ok {
			var err error
			samples, err = p.s.Routes.TelemetrySamples(ctx, b.ServerID, b.BucketStart.Add(-maxSampleGap), b.BucketStart.Add(time.Minute+maxSampleGap), 0)
			if err != nil {
				slog.Debug("workload energy: telemetry lookup failed", "server_id", b.ServerID, "err", err)
				return
			}
			p.samples[key] = samples
		}
		wh, marginal, source = priceWorkloadEnergyBucket(b, samples, srv.cfg, srv.idleW, p.sysPue)
		if source == routing.WorkloadEnergyUnpriced && !expired {
			return
		}
	}
	if err := p.s.Routes.PriceWorkloadEnergyBucket(ctx, b.ContainerID, b.InstanceKey, b.BucketStart, wh, marginal, source); err != nil {
		slog.Debug("workload energy: price bucket failed", "container_id", b.ContainerID, "instance_key", b.InstanceKey, "err", err)
	}
}
