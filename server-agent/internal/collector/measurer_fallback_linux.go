// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package collector

// fallbackVRAMMeasurer is the Linux measurer behind NewVRAMMeasurer: NVIDIA
// compute-apps AND an AMD source side by side, so a mixed host measures both
// vendors (linuxVRAMMeasurer composes them). The AMD source exists when the
// AMD collector does (rocm-smi on PATH, the same check DetectGPUCollectors
// makes): that collector is the only publisher of the PCI join every AMD
// answer is gated on (currentAMDIndex). Which AMD measurer it uses -- DRM
// fdinfo, else KFD sysfs -- is decided after the join appears, never here:
// on boot the agent can run before amdgpu is up (amdSource).
func fallbackVRAMMeasurer() VRAMMeasurer {
	var amd *amdSource
	if NewAMD().Available() {
		amd = &amdSource{
			joined: func() bool { return currentAMDIndex() != nil },
			probe:  probeDRMFdinfo,
			fdinfo: func() func(pids []int) map[int]map[int]int {
				return fdinfoMeasurer{procRoot: linuxProcRoot, index: currentAMDIndex, groupOf: getpgidOwner}.measure
			},
			kfd: NewKFDMeasurer,
		}
	}
	return linuxVRAMMeasurer(NewNvidiaComputeApps(), amd)
}
