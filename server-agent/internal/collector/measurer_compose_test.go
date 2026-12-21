// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package collector

import (
	"reflect"
	"testing"
)

// The fakes below stand in for the per-vendor measurers. The AMD figures are
// the fixtures' (fdinfo-amdgpu-hip.txt: 3461 MiB on card 1; kfd-proc-hip.txt:
// vram_19306 3766919168 B = 3592 MiB for the same process).
var (
	joined     = func() bool { return true }
	nvStub     = func([]int) map[int]map[int]int { return map[int]map[int]int{100: {0: 7874}} }
	fdinfoStub = func([]int) map[int]map[int]int { return map[int]map[int]int{100: {1: 3461}} }
	kfdStub    = func([]int) map[int]map[int]int { return map[int]map[int]int{100: {1: 3592}} }
)

// staticAMD is an AMD source whose measurers exist from the start: the fdinfo
// one when fdinfo is non-nil (the self-probe succeeds), else KFD.
func staticAMD(fdinfo, kfd func([]int) map[int]map[int]int, joined func() bool) *amdSource {
	return &amdSource{
		joined: joined,
		probe:  func() (bool, bool) { return fdinfo != nil, true },
		fdinfo: func() func([]int) map[int]map[int]int { return fdinfo },
		kfd:    func() func([]int) map[int]map[int]int { return kfd },
	}
}

func TestComposeMeasurersMergesVendors(t *testing.T) {
	nv := func([]int) map[int]map[int]int { return map[int]map[int]int{100: {0: 7874}} }
	amd := func([]int) map[int]map[int]int { return map[int]map[int]int{100: {0: 3323}, 200: {1: 3461}} }
	got := composeMeasurers(vendorMeasurer{VendorNVIDIA, nv}, vendorMeasurer{VendorAMD, amd})([]int{100, 200})
	want := map[int]map[GPUKey]int{100: {{VendorNVIDIA, 0}: 7874, {VendorAMD, 0}: 3323}, 200: {{VendorAMD, 1}: 3461}}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

// TestComposeMeasurersOneVendorFailingKeepsTheOther: one vendor's hiccup (an
// nvidia-smi timeout) must not cost the other vendor its measurement, and when
// every vendor returns nothing the composite returns nil -- no measurement,
// never an empty-but-present map.
func TestComposeMeasurersOneVendorFailingKeepsTheOther(t *testing.T) {
	none := func([]int) map[int]map[int]int { return nil }
	amd := func([]int) map[int]map[int]int { return map[int]map[int]int{200: {1: 3461}} }
	got := composeMeasurers(vendorMeasurer{VendorNVIDIA, none}, vendorMeasurer{VendorAMD, amd})([]int{100, 200})
	if want := (map[int]map[GPUKey]int{200: {{VendorAMD, 1}: 3461}}); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	if got := composeMeasurers(vendorMeasurer{VendorNVIDIA, none}, vendorMeasurer{VendorAMD, none})([]int{100}); got != nil {
		t.Fatal(got)
	}
	empty := func([]int) map[int]map[int]int { return map[int]map[int]int{100: {}} }
	if got := composeMeasurers(vendorMeasurer{VendorAMD, empty})([]int{100}); got != nil {
		t.Fatalf("an empty per-pid map is no measurement: %v", got)
	}
}

func TestComposeMeasurersSkipsNilParts(t *testing.T) {
	if composeMeasurers() != nil || composeMeasurers(vendorMeasurer{VendorNVIDIA, nil}) != nil {
		t.Fatal("no part (or only nil parts) must compose to a nil measurer")
	}
	got := composeMeasurers(vendorMeasurer{VendorNVIDIA, nil}, vendorMeasurer{VendorAMD, fdinfoStub})([]int{100})
	if want := (map[int]map[GPUKey]int{100: {{VendorAMD, 1}: 3461}}); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestLinuxMeasurerPrefersFdinfoOverKFD(t *testing.T) {
	m := linuxVRAMMeasurer(nil, staticAMD(fdinfoStub, kfdStub, joined))
	if !reflect.DeepEqual(m.Measurable(), map[string][]string{VendorAMD: {"rocm", "vulkan"}}) {
		t.Fatal(m.Measurable())
	}
}

// TestLinuxMeasurerNeverAddsKFDToFdinfo: KFD and fdinfo read the same
// allocations (KFD's figure is ~130 MiB higher), so adding them would charge
// a ROCm process twice.
func TestLinuxMeasurerNeverAddsKFDToFdinfo(t *testing.T) {
	m := linuxVRAMMeasurer(nil, staticAMD(fdinfoStub, kfdStub, joined))
	if got, want := m.Measure([]int{100}), (map[int]map[GPUKey]int{100: {{VendorAMD, 1}: 3461}}); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestLinuxMeasurerKFDFallbackMeasurability(t *testing.T) {
	m := linuxVRAMMeasurer(nvStub, staticAMD(nil, kfdStub, joined))
	want := map[string][]string{VendorNVIDIA: {"cuda", "vulkan"}, VendorAMD: {"rocm"}}
	if !reflect.DeepEqual(m.Measurable(), want) {
		t.Fatal(m.Measurable())
	}
	got := m.Measure([]int{100})
	if wantM := (map[int]map[GPUKey]int{100: {{VendorNVIDIA, 0}: 7874, {VendorAMD, 1}: 3592}}); !reflect.DeepEqual(got, wantM) {
		t.Fatal(got)
	}
}

// TestLinuxMeasurerNoAMDWithoutJoin: without the collector's PCI join the
// AMD indices the measurer would produce are a guess, so there is neither an
// AMD measurement nor an AMD measurability claim. The join is read at every
// call: it can appear (and go) after construction.
func TestLinuxMeasurerNoAMDWithoutJoin(t *testing.T) {
	for name, amd := range map[string][2]func([]int) map[int]map[int]int{
		"fdinfo": {fdinfoStub, nil},
		"kfd":    {nil, kfdStub},
	} {
		t.Run(name, func(t *testing.T) {
			ok := false
			m := linuxVRAMMeasurer(nvStub, staticAMD(amd[0], amd[1], func() bool { return ok }))
			if _, has := m.Measurable()[VendorAMD]; has {
				t.Fatal(m.Measurable())
			}
			for _, byGPU := range m.Measure([]int{100}) {
				for k := range byGPU {
					if k.Vendor == VendorAMD {
						t.Fatal("amd measured without a join")
					}
				}
			}
			ok = true
			if _, has := m.Measurable()[VendorAMD]; !has {
				t.Fatalf("the join appeared, the AMD measurability did not: %v", m.Measurable())
			}
			if got := m.Measure([]int{100}); len(got[100]) != 2 {
				t.Fatalf("the join appeared, the AMD measurement did not: %v", got)
			}
		})
	}
}

// TestLinuxMeasurerNone: neither nvidia-smi nor the AMD collector -- nothing
// can ever be measured, so there is no Measure at all.
func TestLinuxMeasurerNone(t *testing.T) {
	if m := linuxVRAMMeasurer(nil, nil); m.Measure != nil || m.Measurable == nil || len(m.Measurable()) != 0 {
		t.Fatal("no source: want a nil Measure and an empty (non-nil) Measurable")
	}
}

// TestNvidiaVRAMMeasurer is the Windows and non-Linux shape: one NVIDIA
// source, or none.
func TestNvidiaVRAMMeasurer(t *testing.T) {
	if m := nvidiaVRAMMeasurer(nil); m.Measure != nil || m.Measurable == nil || len(m.Measurable()) != 0 {
		t.Fatal("no source: want a nil Measure and an empty Measurable")
	}
	m := nvidiaVRAMMeasurer(nvStub)
	if !reflect.DeepEqual(m.Measurable(), map[string][]string{VendorNVIDIA: {"cuda", "vulkan"}}) {
		t.Fatal(m.Measurable())
	}
	if got, want := m.Measure([]int{100}), (map[int]map[GPUKey]int{100: {{VendorNVIDIA, 0}: 7874}}); !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

// TestMeasurableReturnsFreshSlices: a caller that edits the list it got must
// not change what the next hardware refresh reports.
func TestMeasurableReturnsFreshSlices(t *testing.T) {
	m := linuxVRAMMeasurer(nvStub, staticAMD(fdinfoStub, nil, joined))
	m.Measurable()[VendorNVIDIA][0] = "bogus"
	m.Measurable()[VendorAMD][0] = "bogus"
	if want := (map[string][]string{VendorNVIDIA: {"cuda", "vulkan"}, VendorAMD: {"rocm", "vulkan"}}); !reflect.DeepEqual(m.Measurable(), want) {
		t.Fatal(m.Measurable())
	}
}

// TestLinuxMeasurerResolvesAMDSourceAfterLateDriver: on boot the agent can
// start before amdgpu has created its render nodes and KFD topology. The AMD
// source must then be chosen once the collector's join appears, not frozen
// as "none" at construction -- that froze a whole agent run without an AMD
// figure. Nothing is probed before the join, and once a source is found it
// is kept.
func TestLinuxMeasurerResolvesAMDSourceAfterLateDriver(t *testing.T) {
	ok, driverUp := false, false
	probes, kfdBuilds := 0, 0
	m := linuxVRAMMeasurer(nil, &amdSource{
		joined: func() bool { return ok },
		probe:  func() (bool, bool) { probes++; return driverUp, driverUp },
		fdinfo: func() func([]int) map[int]map[int]int { return fdinfoStub },
		kfd: func() func([]int) map[int]map[int]int {
			kfdBuilds++
			if !driverUp {
				return nil
			}
			return kfdStub
		},
	})
	if m.Measure == nil {
		t.Fatal("an AMD host whose driver is not up yet must still get a Measure")
	}
	if got := m.Measure([]int{100}); got != nil || len(m.Measurable()) != 0 {
		t.Fatalf("before the join: measured %v, measurable %v", got, m.Measurable())
	}
	if probes != 0 || kfdBuilds != 0 {
		t.Fatalf("probed before the join: %d fdinfo probes, %d KFD builds", probes, kfdBuilds)
	}

	ok = true // joined, but the source is still missing: keep looking
	if got := m.Measure([]int{100}); got != nil {
		t.Fatalf("no source yet, measured %v", got)
	}
	driverUp = true
	want := map[int]map[GPUKey]int{100: {{VendorAMD, 1}: 3461}}
	if got := m.Measure([]int{100}); !reflect.DeepEqual(got, want) {
		t.Fatalf("the driver came up, got %v, want %v", got, want)
	}
	if !reflect.DeepEqual(m.Measurable(), map[string][]string{VendorAMD: {"rocm", "vulkan"}}) {
		t.Fatal(m.Measurable())
	}
	settled := probes
	m.Measure([]int{100})
	m.Measurable()
	if probes != settled {
		t.Fatalf("re-probed after a source was found: %d probes, want %d", probes, settled)
	}
}

// TestAMDSourceKFDInterimUntilRenderNodeOpens: the join can appear while the
// render nodes cannot be opened yet (udev has not applied their group and
// mode; KFD and rocm-smi need only sysfs). That decides nothing: KFD answers
// meanwhile, the probe is repeated, and fdinfo takes over once a node opens --
// a node that cannot be opened must not lock in ROCm-only measurement.
func TestAMDSourceKFDInterimUntilRenderNodeOpens(t *testing.T) {
	opens := false
	probes, kfdBuilds := 0, 0
	m := linuxVRAMMeasurer(nil, &amdSource{
		joined: joined,
		probe:  func() (bool, bool) { probes++; return opens, opens },
		fdinfo: func() func([]int) map[int]map[int]int { return fdinfoStub },
		kfd:    func() func([]int) map[int]map[int]int { kfdBuilds++; return kfdStub },
	})
	for range 2 {
		if got, want := m.Measure([]int{100}), (map[int]map[GPUKey]int{100: {{VendorAMD, 1}: 3592}}); !reflect.DeepEqual(got, want) {
			t.Fatalf("no node opens yet: got %v, want the KFD figure %v", got, want)
		}
	}
	if !reflect.DeepEqual(m.Measurable(), map[string][]string{VendorAMD: {"rocm"}}) {
		t.Fatal(m.Measurable())
	}
	if probes != 3 || kfdBuilds != 1 {
		t.Fatalf("probes = %d (want 3, one per call), KFD builds = %d (want 1)", probes, kfdBuilds)
	}
	opens = true
	if got, want := m.Measure([]int{100}), (map[int]map[GPUKey]int{100: {{VendorAMD, 1}: 3461}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("a node opened: got %v, want the fdinfo figure %v", got, want)
	}
	settled := probes
	m.Measure([]int{100})
	if probes != settled {
		t.Fatalf("re-probed after fdinfo was chosen: %d probes, want %d", probes, settled)
	}
}

// TestAMDSourceDoesNotLatchANothing: a probe that decides "no fdinfo VRAM"
// while KFD is not usable yet leaves nothing to keep, so the next call looks
// again rather than answering nothing for good.
func TestAMDSourceDoesNotLatchANothing(t *testing.T) {
	kfdReady, probes := false, 0
	m := linuxVRAMMeasurer(nil, &amdSource{
		joined: joined,
		probe:  func() (bool, bool) { probes++; return false, true },
		fdinfo: func() func([]int) map[int]map[int]int { return fdinfoStub },
		kfd: func() func([]int) map[int]map[int]int {
			if !kfdReady {
				return nil
			}
			return kfdStub
		},
	})
	if got := m.Measure([]int{100}); got != nil {
		t.Fatal(got)
	}
	kfdReady = true
	if got, want := m.Measure([]int{100}), (map[int]map[GPUKey]int{100: {{VendorAMD, 1}: 3592}}); !reflect.DeepEqual(got, want) || probes != 2 {
		t.Fatalf("got %v after %d probes, want %v after 2", got, probes, want)
	}
}

// TestAMDSourceKeepsKFDWhenTheKernelLacksFdinfoVRAM: a probe that opened a
// node and found no drm-memory-vram is the kernel's answer, so KFD is kept
// without probing again. Once decided, the join going away still silences
// every AMD answer.
func TestAMDSourceKeepsKFDWhenTheKernelLacksFdinfoVRAM(t *testing.T) {
	ok, probes := true, 0
	m := linuxVRAMMeasurer(nil, &amdSource{
		joined: func() bool { return ok },
		probe:  func() (bool, bool) { probes++; return false, true },
		fdinfo: func() func([]int) map[int]map[int]int { t.Fatal("fdinfo built without drm-memory-vram"); return nil },
		kfd:    func() func([]int) map[int]map[int]int { return kfdStub },
	})
	m.Measure([]int{100})
	m.Measurable()
	if got, want := m.Measure([]int{100}), (map[int]map[GPUKey]int{100: {{VendorAMD, 1}: 3592}}); !reflect.DeepEqual(got, want) || probes != 1 {
		t.Fatalf("got %v after %d probes, want %v after 1", got, probes, want)
	}
	ok = false
	if got := m.Measure([]int{100}); got != nil || len(m.Measurable()) != 0 {
		t.Fatalf("the join went away: measured %v, measurable %v", got, m.Measurable())
	}
}
