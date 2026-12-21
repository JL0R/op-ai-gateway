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

// amdSource is the host's AMD per-process VRAM source, chosen on first use
// after the collector's PCI join rather than at construction. The agent can
// start before amdgpu has created its render nodes and KFD topology (a
// systemd unit racing the driver on boot); a choice made then would find
// neither and leave the whole agent run without an AMD figure. The join is
// published only once rocm-smi and the KFD topology both describe the GPUs,
// so by then the driver is up and the choice is made against the real
// device. Until a source is found it is looked for again at each call (a
// render-node open and a sysfs read, and only while joined); once found it is
// kept for the life of the process.
//
// The DRM fdinfo measurer is chosen when the self-probe finds drm-memory-vram
// in this kernel's amdgpu fdinfo (it covers ROCm and Vulkan), else KFD sysfs
// (ROCm only). KFD is a fallback only, never added to fdinfo: both read the
// same allocations.
type amdSource struct {
	joined func() bool                                 // the collector's PCI join is published
	probe  func() bool                                 // the kernel's amdgpu fdinfo carries drm-memory-vram
	fdinfo func() func(pids []int) map[int]map[int]int // builds the fdinfo measurer
	kfd    func() func(pids []int) map[int]map[int]int // builds the KFD measurer, nil when KFD is unusable

	mu       sync.Mutex
	measure  func(pids []int) map[int]map[int]int
	backends func() []string
}

// current returns the chosen measurer and its backends, choosing one first if
// none is chosen yet. Both are nil while the join is missing -- without it an
// AMD index would be a guess, and a guess is never measured against -- or
// while no source can be found yet.
func (s *amdSource) current() (func(pids []int) map[int]map[int]int, func() []string) {
	if !s.joined() {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.measure == nil {
		if s.probe() {
			s.measure, s.backends = s.fdinfo(), amdFdinfoMeasurable
		} else if k := s.kfd(); k != nil {
			s.measure, s.backends = k, amdKFDMeasurable
		}
	}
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
