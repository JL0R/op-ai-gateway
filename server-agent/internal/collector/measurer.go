// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package collector

import "sync"

// VRAMMeasurer is the host's per-process, per-GPU VRAM measurement, built once
// by NewVRAMMeasurer.
//
// Measure answers runtime.Manager.SetMeasurer's question -- pid -> GPU key ->
// MiB for the group each pid leads -- and is nil when the host has no source
// at all (the operator's estimates stand). A GPU absent from an answer is "not
// measured", never 0: a present key overrides the operator's estimate.
//
// Measurable reports, per vendor, the backends whose per-process VRAM Measure
// can see (`cuda`, `rocm`, `vulkan`); the hardware report carries it so the
// gateway does not assume measurability. It is never nil and is evaluated at
// each call, because the AMD part depends on the collector's PCI join, which
// can appear or go after construction.
type VRAMMeasurer struct {
	Measure    func(pids []int) map[int]map[GPUKey]int
	Measurable func() map[string][]string
}

// vendorMeasurer is one vendor's measurer, which answers by that vendor's GPU
// index alone.
type vendorMeasurer struct {
	vendor  string
	measure func(pids []int) map[int]map[int]int
}

// composeMeasurers runs every non-nil part and merges the answers per pid.
// The keys never collide because they carry the vendor, so a mixed host
// measures both vendors at once, and one vendor returning nothing (an
// nvidia-smi timeout) costs the other nothing. It returns a nil measurer when
// no part is non-nil, and a nil answer when every part answered nil or empty.
func composeMeasurers(parts ...vendorMeasurer) func(pids []int) map[int]map[GPUKey]int {
	var live []vendorMeasurer
	for _, p := range parts {
		if p.measure != nil {
			live = append(live, p)
		}
	}
	if len(live) == 0 {
		return nil
	}
	return func(pids []int) map[int]map[GPUKey]int {
		var out map[int]map[GPUKey]int
		for _, p := range live {
			out = mergeVendorAnswer(out, p.vendor, p.measure(pids))
		}
		return out
	}
}

// mergeVendorAnswer adds one vendor's answer (pid -> that vendor's GPU index
// -> MiB) to out under vendor-carrying keys and returns out, allocated only
// once there is a value to hold.
func mergeVendorAnswer(out map[int]map[GPUKey]int, vendor string, answer map[int]map[int]int) map[int]map[GPUKey]int {
	for pid, byIndex := range answer {
		for idx, mib := range byIndex {
			if out == nil {
				out = make(map[int]map[GPUKey]int)
			}
			if out[pid] == nil {
				out[pid] = make(map[GPUKey]int)
			}
			out[pid][GPUKey{Vendor: vendor, Index: idx}] = mib
		}
	}
	return out
}

// Backend lists per source. NVIDIA's measurers (Linux compute-apps, Windows
// PDH) see CUDA and Vulkan processes alike; AMD's DRM fdinfo sees every
// amdgpu client (ROCm and Vulkan), KFD only processes that opened /dev/kfd.
func nvidiaMeasurable() []string        { return []string{"cuda", "vulkan"} }
func amdFdinfoMeasurable() []string     { return []string{"rocm", "vulkan"} }
func amdKFDMeasurable() []string        { return []string{"rocm"} }
func noMeasurable() map[string][]string { return map[string][]string{} }

// nvidiaVRAMMeasurer is the single-source shape of Windows (PDH) and of every
// platform that is neither Windows nor Linux (compute-apps): NVIDIA or none.
func nvidiaVRAMMeasurer(nvidia func(pids []int) map[int]map[int]int) VRAMMeasurer {
	if nvidia == nil {
		return VRAMMeasurer{Measurable: noMeasurable}
	}
	return VRAMMeasurer{
		Measure:    composeMeasurers(vendorMeasurer{VendorNVIDIA, nvidia}),
		Measurable: func() map[string][]string { return map[string][]string{VendorNVIDIA: nvidiaMeasurable()} },
	}
}

// amdSource is the host's AMD per-process VRAM source, chosen after the
// collector's PCI join appears rather than at construction. The agent can
// start before amdgpu has created its render nodes and KFD topology (a
// systemd unit racing the driver on boot); a choice made then would find
// neither and leave the whole agent run without an AMD figure.
//
// The DRM fdinfo measurer is preferred: it covers ROCm and Vulkan. It is
// chosen when the self-probe opens an amdgpu render node and finds
// drm-memory-vram in its fdinfo. A probe that opened a node and found no key
// is a decision too: this kernel's fdinfo lacks it, so KFD sysfs (ROCm only)
// is the source for good. A probe that could open no node decides nothing --
// the nodes may not exist yet, or udev may not yet have applied their group
// and mode while the sysfs reads behind the join already work -- so KFD then
// answers in the meantime and the probe is repeated at the next call, until
// it can decide. KFD is never added to fdinfo: both read the same
// allocations.
//
// Both measurers read the join's PCI→index map and answer nothing while it is
// missing; once decided, the choice is kept for the life of the process.
type amdSource struct {
	joined func() bool                                 // the collector's PCI join is published
	probe  func() (fdinfo, decided bool)               // the self-probe; decided: it could open a render node
	fdinfo func() func(pids []int) map[int]map[int]int // builds the fdinfo measurer
	kfd    func() func(pids []int) map[int]map[int]int // builds the KFD measurer, nil while KFD is unusable

	mu       sync.Mutex
	decided  bool
	kfdOnce  func(pids []int) map[int]map[int]int // the KFD measurer once built
	measure  func(pids []int) map[int]map[int]int
	backends func() []string
}

// current returns the measurer to use now and its backends, both nil while
// the join is missing -- without it an AMD index would be a guess, and a
// guess is never measured against -- or while no source can answer yet.
func (s *amdSource) current() (func(pids []int) map[int]map[int]int, func() []string) {
	if !s.joined() {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.decided {
		return s.measure, s.backends
	}
	fdinfo, decided := s.probe()
	if fdinfo {
		s.decided, s.measure, s.backends = true, s.fdinfo(), amdFdinfoMeasurable
		return s.measure, s.backends
	}
	if s.kfdOnce == nil {
		s.kfdOnce = s.kfd()
	}
	s.measure, s.backends = nil, nil
	if s.kfdOnce != nil {
		s.measure, s.backends = s.kfdOnce, amdKFDMeasurable
	}
	// A decision with no usable KFD is not latched: a later call may find it.
	s.decided = decided && s.kfdOnce != nil
	return s.measure, s.backends
}

// linuxVRAMMeasurer assembles the Linux measurer from NVIDIA compute-apps and
// the AMD source; amd is nil on a host without the AMD collector (no rocm-smi),
// where no join can ever be published. Every AMD answer and the AMD
// measurability come from amd.current, read at every call, so they appear
// once the join and a source do and go while the join is missing.
func linuxVRAMMeasurer(nvidia func(pids []int) map[int]map[int]int, amd *amdSource) VRAMMeasurer {
	var amdMeasure func(pids []int) map[int]map[int]int
	if amd != nil {
		amdMeasure = func(pids []int) map[int]map[int]int {
			measure, _ := amd.current()
			if measure == nil {
				return nil
			}
			return measure(pids)
		}
	}
	return VRAMMeasurer{
		Measure: composeMeasurers(vendorMeasurer{VendorNVIDIA, nvidia}, vendorMeasurer{VendorAMD, amdMeasure}),
		Measurable: func() map[string][]string {
			out := noMeasurable()
			if nvidia != nil {
				out[VendorNVIDIA] = nvidiaMeasurable()
			}
			if amd != nil {
				if _, backends := amd.current(); backends != nil {
					out[VendorAMD] = backends()
				}
			}
			return out
		},
	}
}
