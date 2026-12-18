// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"math"
	"op-ai-gateway/internal/routing"
	"time"
)

// containerAdjustment is what a host's containers leave of its energy inputs
// over one event's window: the telemetry samples lowered by the containers'
// power (subtractContainerPower), the configured EstimatedWatts lowered by
// their estimated share (subtractContainerEstimate) and the idle draw lowered
// by the part of it their buckets already carry (subtractContainerIdle).
//
// The engine judges which tier applies on the host's raw inputs and
// attributes with these (energyTiers12): a host whose power the containers
// used up entirely is still priced by the tier its telemetry or configuration
// supports, at 0 Wh, never by a lower one.
type containerAdjustment struct {
	samples        []routing.TelemetrySample
	estimatedWatts float64
	idleW          float64
}

// newContainerAdjustment builds a host's containerAdjustment from its
// container buckets around the window [start, end), or nil when none of them
// is priced -- the host's inputs are then used exactly as read. cfg carries
// the host's raw EstimatedWatts and its effective PUE.
func newContainerAdjustment(samples []routing.TelemetrySample, buckets []routing.WorkloadEnergyBucket, cfg ServerEnergyConfig, idleW float64, start, end time.Time) *containerAdjustment {
	priced := false
	for _, b := range buckets {
		if containerBucketPriced(b) {
			priced = true
			break
		}
	}
	if !priced {
		return nil
	}
	return &containerAdjustment{
		samples:        subtractContainerPower(samples, buckets, effectivePue(cfg, 0)),
		estimatedWatts: subtractContainerEstimate(cfg.EstimatedWatts, buckets, start, end),
		idleW:          subtractContainerIdle(idleW, buckets, start, end),
	}
}

// containerBucketPriced reports whether a container bucket carries a price
// the AI side subtracts: measured or estimated. A bucket stamped unpriced, or
// not priced yet, subtracts nothing.
func containerBucketPriced(b routing.WorkloadEnergyBucket) bool {
	return b.EnergySource == routing.WorkloadEnergyMeasured || b.EnergySource == routing.WorkloadEnergyEstimated
}

// containerWattsByMinute is the containers' average raw power (before the
// PUE) per UTC minute (keyed by the minute's Unix seconds), from the priced
// buckets: EnergyWh × 60 / pue, summed over the minute's containers. nil when
// no bucket is priced.
func containerWattsByMinute(buckets []routing.WorkloadEnergyBucket, pue float64) map[int64]float64 {
	if !positiveFinite(pue) {
		pue = 1
	}
	var out map[int64]float64
	for _, b := range buckets {
		if !containerBucketPriced(b) {
			continue
		}
		w := cleanNonNeg(b.EnergyWh * 60 / pue)
		if w == 0 {
			continue
		}
		if out == nil {
			out = map[int64]float64{}
		}
		out[b.BucketStart.Truncate(time.Minute).Unix()] += w
	}
	return out
}

// subtractContainerPower lowers each sample's power by the containers'
// average raw watts in that sample's UTC minute (containerWattsByMinute, with
// pue the effective PUE the buckets were priced with), so the AI engine
// attributes only what the containers did not use: SystemPowerW when the
// sample has a reading (the measured whole-server source, serverPowerW) and
// CPUPowerW, each floored at 0. GPU readings are kept: a container's share is
// CPU time.
//
// A whole-server reading the containers used up entirely (lowered to 0) also
// zeroes the copy's CPU and GPU readings: serverPowerW would otherwise read a
// SystemPowerW of 0 as "no reading" and fall back to the GPU+CPU sum, pricing
// power the containers already took. The sample stays on the whole-server
// basis at 0 W.
//
// The lowered samples are copies with their own pointers and GPU slices; the
// input is never modified. Without a priced bucket the input is returned as
// it is (identity).
func subtractContainerPower(samples []routing.TelemetrySample, buckets []routing.WorkloadEnergyBucket, pue float64) []routing.TelemetrySample {
	watts := containerWattsByMinute(buckets, pue)
	if len(watts) == 0 {
		return samples
	}
	out := make([]routing.TelemetrySample, len(samples))
	for i, smp := range samples {
		out[i] = smp
		if w := watts[smp.ReportedAt.Truncate(time.Minute).Unix()]; w != 0 {
			out[i] = lowerSampleByContainers(smp, w)
		}
	}
	return out
}

// lowerSampleByContainers is subtractContainerPower for one sample: a copy
// with the containers' raw power w taken off its CPU and its whole-server
// reading, zeroing the copy's CPU and GPU readings when the whole-server
// reading is used up entirely.
func lowerSampleByContainers(smp routing.TelemetrySample, w float64) routing.TelemetrySample {
	out := smp
	if smp.CPUPowerW != nil {
		lowered := math.Max(0, sanitizeWatts(*smp.CPUPowerW)-w)
		out.CPUPowerW = &lowered
	}
	if smp.SystemPowerW == nil {
		return out
	}
	v := *smp.SystemPowerW
	if !positiveFinite(v) {
		return out // not a whole-server reading: the GPU+CPU sum is the basis
	}
	lowered := math.Max(0, v-w)
	out.SystemPowerW = &lowered
	if lowered == 0 {
		zero := 0.0
		out.CPUPowerW = &zero
		out.GPUs = zeroedGPUs(smp.GPUs)
	}
	return out
}

// zeroedGPUs is a copy of gpus with every reading's power at 0 (nil stays
// nil, empty stays empty).
func zeroedGPUs(gpus []routing.GPUSample) []routing.GPUSample {
	if len(gpus) == 0 {
		return gpus
	}
	out := make([]routing.GPUSample, len(gpus))
	for j, g := range gpus {
		g.PowerW = 0
		out[j] = g
	}
	return out
}

// positiveFinite reports whether v is a real reading above 0: false for NaN,
// ±Inf, 0 and negatives.
func positiveFinite(v float64) bool {
	return v > 0 && !math.IsInf(v, 0)
}

// minuteOverlaps calls fn for every priced bucket overlapping the window
// [start, end), with the seconds it overlaps.
func minuteOverlaps(buckets []routing.WorkloadEnergyBucket, start, end time.Time, fn func(b routing.WorkloadEnergyBucket, overlapS float64)) {
	for _, b := range buckets {
		if !containerBucketPriced(b) {
			continue
		}
		from := b.BucketStart.Truncate(time.Minute)
		if s := overlapSeconds(from, from.Add(time.Minute), start, end); s > 0 {
			fn(b, s)
		}
	}
}

// subtractContainerEstimate is Tier 2's form of subtractContainerPower: it
// lowers a server's configured EstimatedWatts by the containers' estimated
// share of it, time-weighted over the event's window [start, end). In each
// UTC minute the containers draw the sum of their priced buckets' shares
// (workloadEnergyShare, at most the whole server) times estimatedW -- what an
// estimated bucket is priced from, before the PUE. The result is floored at
// 0 (the engine still prices Tier 2 then, at 0 Wh: containerAdjustment).
// Without a priced bucket overlapping the window, or with no real window,
// estimatedW is returned as it is (identity).
func subtractContainerEstimate(estimatedW float64, buckets []routing.WorkloadEnergyBucket, start, end time.Time) float64 {
	if !positiveFinite(estimatedW) || !end.After(start) {
		return estimatedW
	}
	shares := map[int64]float64{}
	overlaps := map[int64]float64{}
	minuteOverlaps(buckets, start, end, func(b routing.WorkloadEnergyBucket, s float64) {
		m := b.BucketStart.Truncate(time.Minute).Unix()
		shares[m] += workloadEnergyShare(b)
		overlaps[m] = s
	})
	var wattSeconds float64
	for m, share := range shares {
		wattSeconds += math.Min(1, share) * estimatedW * overlaps[m]
	}
	if wattSeconds == 0 {
		return estimatedW
	}
	return math.Max(0, estimatedW-wattSeconds/end.Sub(start).Seconds())
}

// subtractContainerIdle lowers the idle draw the AI side subtracts for its
// marginal figure by the idle part the containers' buckets already carry,
// time-weighted over the window [start, end): a bucket's marginal energy is
// its total less its share of the idle draw (priceWorkloadEnergyBucket), so
// (EnergyWh − EnergyMarginalWh) × 60 is the idle watts it took in its minute,
// in the same PUE-scaled units as idleW. The AI marginal plus the containers'
// marginal is then the host's marginal. On a bucket priced from the
// whole-server watts or from EstimatedWatts this is idleW × the containers'
// share; on one priced from the CPU package watts it is what that bucket's
// marginal left out (its marginal is computed on the whole-server basis and
// clamped to its total). Floored at 0; without a priced bucket overlapping the
// window, or with no real window, idleW is returned as it is (identity).
func subtractContainerIdle(idleW float64, buckets []routing.WorkloadEnergyBucket, start, end time.Time) float64 {
	if math.IsNaN(idleW) || idleW <= 0 || !end.After(start) {
		return idleW
	}
	var wattSeconds float64
	minuteOverlaps(buckets, start, end, func(b routing.WorkloadEnergyBucket, s float64) {
		wattSeconds += cleanNonNeg((b.EnergyWh-b.EnergyMarginalWh)*60) * s
	})
	if wattSeconds == 0 {
		return idleW
	}
	return math.Max(0, idleW-wattSeconds/end.Sub(start).Seconds())
}
