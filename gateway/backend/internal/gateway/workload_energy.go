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
)

// workloadCPUDelta is CPU time a container used in one UTC minute, with the
// host's busy CPU time over the same interval.
type workloadCPUDelta struct {
	ContainerID     string
	BucketStart     time.Time
	CPUSeconds      float64
	HostBusySeconds float64
}

// workloadCPUReading is a container's last cumulative CPU reading, plus its
// definition's name once looked up (named) for the current series.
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
	containers map[string]*workloadCPUReading
}

// workloadCPUAccumulator turns the agents' cumulative container and host CPU
// counters into per-minute deltas. Its state lives in memory only: after a
// gateway restart the first reading of every counter starts a new series.
// The zero value is ready to use.
type workloadCPUAccumulator struct {
	mu      sync.Mutex
	servers map[string]*workloadCPUServer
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
// at most workloadCPUMaxGap; anything else starts a new series. A delta over
// several minutes is split by time proportion, and each piece carries the
// host's busy time over the same span (0 when the host counter has no delta).
// An idle running container still gets its pieces, so its buckets carry the
// host's busy time it shared. A nil block forgets the server.
func (a *workloadCPUAccumulator) observe(serverID string, caps *portal.WorkloadCaps, at time.Time) []workloadCPUDelta {
	a.mu.Lock()
	defer a.mu.Unlock()
	if caps == nil {
		delete(a.servers, serverID)
		return nil
	}
	if a.servers == nil {
		a.servers = map[string]*workloadCPUServer{}
	}
	st := a.servers[serverID]
	if st == nil {
		st = &workloadCPUServer{containers: map[string]*workloadCPUReading{}}
		a.servers[serverID] = st
	}
	at = at.UTC()

	// The host's busy time is a rate over its own interval, read back over
	// each container's interval below. 0 is "no reading": the last one stays.
	var hostRate float64
	var hostFrom time.Time
	hostOK := false
	if caps.HostCPUBusyNanos > 0 {
		if !st.hostAt.IsZero() {
			var busy float64
			if busy, hostOK = counterDelta(st.hostBusy, caps.HostCPUBusyNanos, st.hostAt, at); hostOK {
				hostFrom = st.hostAt
				hostRate = busy / at.Sub(hostFrom).Seconds()
			}
		}
		st.hostBusy, st.hostAt = caps.HostCPUBusyNanos, at
	}

	seen := make(map[string]bool, len(caps.Containers))
	var out []workloadCPUDelta
	for _, c := range caps.Containers {
		if c.DockerID == "" || c.CPUNanos == 0 {
			continue // no series without a Docker id and a reading
		}
		seen[c.ID] = true
		prev := st.containers[c.ID]
		cur := &workloadCPUReading{dockerID: c.DockerID, cpuNanos: c.CPUNanos, at: at}
		st.containers[c.ID] = cur
		if prev == nil || prev.dockerID != c.DockerID {
			continue
		}
		cur.name, cur.named = prev.name, prev.named
		cpu, ok := counterDelta(prev.cpuNanos, c.CPUNanos, prev.at, at)
		if !ok {
			continue
		}
		span := at.Sub(prev.at).Seconds()
		for m := prev.at.Truncate(time.Minute); m.Before(at); m = m.Add(time.Minute) {
			pieceFrom, pieceTo := maxTime(prev.at, m), minTime(at, m.Add(time.Minute))
			if !pieceTo.After(pieceFrom) {
				continue
			}
			d := workloadCPUDelta{ContainerID: c.ID, BucketStart: m, CPUSeconds: cpu * pieceTo.Sub(pieceFrom).Seconds() / span}
			if hostOK {
				d.HostBusySeconds = hostRate * overlapSeconds(pieceFrom, pieceTo, hostFrom, at)
			}
			if d.CPUSeconds > 0 || (d.HostBusySeconds > 0 && c.State == workloadContainerRunning) {
				out = append(out, d)
			}
		}
	}
	for id := range st.containers {
		if !seen[id] {
			delete(st.containers, id)
		}
	}
	return out
}

// name returns the cached definition name of a container in its current
// series, if one was looked up.
func (a *workloadCPUAccumulator) name(serverID, containerID string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st := a.servers[serverID]; st != nil {
		if r := st.containers[containerID]; r != nil && r.named {
			return r.name, true
		}
	}
	return "", false
}

// rememberName caches a container's definition name for its current series.
func (a *workloadCPUAccumulator) rememberName(serverID, containerID, name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st := a.servers[serverID]; st != nil {
		if r := st.containers[containerID]; r != nil {
			r.name, r.named = name, true
		}
	}
}

// noteWorkloadCPU feeds one telemetry sample's workload block into the
// accumulator and adds every resulting delta into its bucket. The bucket
// copies the definition's and the server's names at its first write, so the
// history keeps them after a delete. Best-effort: a failed write is logged
// and the sample's other deltas still land.
func (s *Server) noteWorkloadCPU(ctx context.Context, server routing.AIServer, caps *portal.WorkloadCaps, at time.Time) {
	if s.Routes == nil {
		return
	}
	for _, d := range s.workloadCPU.observe(server.ID, caps, at) {
		b := routing.WorkloadEnergyBucket{
			ContainerID: d.ContainerID, ContainerName: s.workloadContainerName(ctx, server.ID, d.ContainerID),
			ServerID: server.ID, ServerName: server.Name, BucketStart: d.BucketStart,
			CPUSeconds: d.CPUSeconds, HostBusySeconds: d.HostBusySeconds,
		}
		if err := s.Routes.AddWorkloadEnergyCPU(ctx, b); err != nil {
			slog.Debug("workload energy: bucket add failed", "server_id", server.ID, "container_id", d.ContainerID, "err", err)
		}
	}
}

// workloadContainerName is the definition's name, looked up once per series.
// A deleted definition caches the empty name (the bucket's stored name is
// kept); a failed lookup is retried with the next delta.
func (s *Server) workloadContainerName(ctx context.Context, serverID, containerID string) string {
	if name, ok := s.workloadCPU.name(serverID, containerID); ok {
		return name
	}
	c, err := s.Routes.WorkloadContainer(ctx, containerID)
	switch {
	case err == nil:
		s.workloadCPU.rememberName(serverID, containerID, c.Name)
		return c.Name
	case errors.Is(err, store.ErrNotFound):
		s.workloadCPU.rememberName(serverID, containerID, "")
	default:
		slog.Debug("workload energy: container lookup failed", "container_id", containerID, "err", err)
	}
	return ""
}

// workloadEnergyShare is the container's share of the host's power in a
// bucket: its CPU seconds over the host's busy seconds, clamped to [0, 1], and
// 0 when the host was not busy (or a value is not a number).
func workloadEnergyShare(b routing.WorkloadEnergyBucket) float64 {
	if !(b.HostBusySeconds > 0) || !(b.CPUSeconds > 0) || math.IsInf(b.HostBusySeconds, 0) {
		return 0
	}
	return math.Min(1, b.CPUSeconds/b.HostBusySeconds)
}

// workloadPowerW is a sample's CPU power after PUE: the CPU package watts when
// reported, else the system watts, else 0 (no reading for the CPU).
func workloadPowerW(sample routing.TelemetrySample, pue float64) float64 {
	for _, p := range []*float64{sample.CPUPowerW, sample.SystemPowerW} {
		if p != nil {
			if v := *p; v > 0 && !math.IsInf(v, 0) {
				return v * pue
			}
		}
	}
	return 0
}

// measuredWorkloadWh integrates workloadPowerW over [start, end) when the
// samples cover it under the Tier 1 rule (tier1CoverageOK, maxSampleGap) with
// at least one positive reading; ok is false otherwise.
func measuredWorkloadWh(start, end time.Time, samples []routing.TelemetrySample, pue float64) (float64, bool) {
	if len(samples) == 0 {
		return 0, false
	}
	sorted := append([]routing.TelemetrySample(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ReportedAt.Before(sorted[j].ReportedAt) })
	if !tier1CoverageOK(start, end, sorted) {
		return 0, false
	}
	var wh float64
	positive := false
	for _, st := range buildPowerStepsWith(start, end, sorted, func(sample routing.TelemetrySample) float64 {
		return workloadPowerW(sample, pue)
	}) {
		if st.watts > 0 {
			positive = true
		}
		wh += st.watts * st.to.Sub(st.from).Seconds() / 3600
	}
	return wh, positive
}

// priceWorkloadEnergyBucket prices one minute bucket. share is the
// container's CPU seconds over the host's busy seconds (workloadEnergyShare).
//
//   - measured: share × the integral of PUE × CPU package watts (else system
//     watts) over the minute, when the samples cover it (maxSampleGap);
//   - estimated: share × EstimatedWatts × PUE × 60 s;
//   - otherwise unpriced with 0 Wh; the caller decides whether to stamp it.
//
// The marginal figure subtracts share × idleW × PUE × 60 s, floored at 0. The
// PUE is cfg's, else sysPue, else 1 (effectivePue).
func priceWorkloadEnergyBucket(b routing.WorkloadEnergyBucket, samples []routing.TelemetrySample, cfg ServerEnergyConfig, idleW, sysPue float64) (wh, marginal float64, source string) {
	share := workloadEnergyShare(b)
	pue := effectivePue(cfg, sysPue)
	start := b.BucketStart
	end := start.Add(time.Minute)
	minuteH := time.Minute.Hours()
	idleWh := share * sanitizeWatts(idleW) * pue * minuteH
	if hostWh, ok := measuredWorkloadWh(start, end, samples, pue); ok {
		wh = cleanNonNeg(share * hostWh)
		return wh, cleanNonNeg(wh - idleWh), routing.WorkloadEnergyMeasured
	}
	if v := cfg.EstimatedWatts; v > 0 && !math.IsInf(v, 0) {
		wh = cleanNonNeg(share * v * pue * minuteH)
		return wh, cleanNonNeg(wh - idleWh), routing.WorkloadEnergyEstimated
	}
	return 0, 0, routing.WorkloadEnergyUnpriced
}

// workloadEnergyCursor is where the next pass resumes walking the unpriced
// buckets inside the backfill window; zero restarts at the window's start.
type workloadEnergyCursor struct {
	mu   sync.Mutex
	from time.Time
}

func (c *workloadEnergyCursor) get() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.from
}

func (c *workloadEnergyCursor) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.from = t
}

// reconcileWorkloadEnergy prices the container buckets whose minute ended at
// least settle ago. A bucket inside the backfill window that no tier can
// price keeps its empty source, so it is priced when telemetry or an
// EstimatedWatts appears later; once the window has passed it is stamped
// unpriced (0 Wh). A bucket of a deleted server is stamped unpriced at once.
//
// The window is walked oldest first, at most workloadEnergyPagesPerPass pages
// per pass, resuming where the last pass stopped and starting over after the
// newest bucket: retried buckets cost a bounded amount per pass and never keep
// a newer bucket from being priced.
func (s *Server) reconcileWorkloadEnergy(ctx context.Context, now time.Time, settle, backfill time.Duration) {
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

	from := s.workloadEnergyCursor.get()
	if from.Before(notBefore) {
		from = notBefore
	}
	for page := 0; page < workloadEnergyPagesPerPass; page++ {
		if from.After(notAfter) {
			from = time.Time{}
			break
		}
		rows, err := s.Routes.UnpricedWorkloadEnergyBuckets(ctx, from, notAfter, workloadEnergyBatchLimit)
		if err != nil {
			slog.Debug("workload energy: list unpriced buckets failed", "err", err)
			break
		}
		for _, b := range rows {
			p.price(ctx, b, false)
		}
		if len(rows) < workloadEnergyBatchLimit {
			from = time.Time{}
			break
		}
		// The next page starts at this page's last minute, whose buckets past
		// the limit it has not seen; a page filled by one minute moves on.
		next := rows[len(rows)-1].BucketStart
		if !next.After(from) {
			next = from.Add(time.Minute)
		}
		from = next
	}
	s.workloadEnergyCursor.set(from)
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
	if err := p.s.Routes.PriceWorkloadEnergyBucket(ctx, b.ContainerID, b.BucketStart, wh, marginal, source); err != nil {
		slog.Debug("workload energy: price bucket failed", "container_id", b.ContainerID, "err", err)
	}
}
