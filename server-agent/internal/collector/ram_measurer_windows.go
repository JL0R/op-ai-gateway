// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build windows

package collector

import (
	"log/slog"
	"math"
	"unsafe"

	"golang.org/x/sys/windows"
)

// This file is the Windows half of the per-process host-RAM measurer
// (runtime.Manager.SetRAMMeasurer's func shape: the manager's own live
// managed-pid set in, pid -> MB out). Its non-Windows counterpart is
// ram_measurer_other.go.
//
// THE METRIC IS THE WORKING SET, the pages the process currently has resident
// in physical memory -- what the "Working set (memory)" column on Task
// Manager's Details tab and gopsutil's Windows RSS show, and the same quantity
// the other platforms' RSS measures. It counts the process's private pages AND
// the shareable ones,
// and the shareable ones are the point: Windows classes every page of a
// mapped file view as shareable, even when this process is the only one that
// maps the file. llama.cpp and its relatives map the weights (mmap is the
// default, and `--load-mode mmap` with `--lazy-mode on` faults CPU-resident
// tensors in only when they are first touched), so a model's host-RAM
// footprint is largely resident pages of a mapped file.
//
// The private working set, which this measurer read before, leaves all of
// those out: a model whose CPU tensors were faulted in on demand showed the
// same small figure while its real residency grew by gigabytes (a Strata job
// read 7.7 GB while host RAM in use fell by about 11.5 GB at its stop, a gap
// that mapped pages are at least part of). An under-count is the dangerous
// direction for host-RAM PLACEMENT (admission
// charges a process less than it occupies), so the working set is used and
// its own caveat accepted: shareable DLL pages (the CUDA/ggml libraries) are
// counted once per process that maps them, which overstates by roughly the
// DLL footprint per process -- the safe direction, and the same one the Unix
// RSS errs in with reclaimable page cache.
//
// MECHANISM: GetProcessMemoryInfo (psapi) with the plain
// PROCESS_MEMORY_COUNTERS layout, per pid, through a
// PROCESS_QUERY_LIMITED_INFORMATION handle (the weakest access right that
// works, and one the agent always holds on the model children it spawned
// itself). WorkingSetSize is in the oldest layout, so every Windows build the
// agent runs on fills it (the private working set needed the
// PROCESS_MEMORY_COUNTERS_EX2 layout of Windows 10 1809 and later). It is a
// direct per-process read: no counter instance names to join back to pids,
// no subprocess, no shell. It runs on the manager's off-owner measurement
// goroutine, so a handful of in-process syscalls per beat is far below
// anything that matters. It follows the same system-DLL-only loading rule and
// up-front export resolution as the VRAM measurer (nvidia_pdh_windows.go,
// which carries the reasoning).
//
// This file is the SYSCALL half and is reviewed rather than tested: CI
// (ubuntu-latest) never compiles, vets or runs it. `GOOS=windows go vet ./...`
// compiles it on any machine, and the layout assertions below turn a wrong
// struct into a compile error there instead of a silently garbled reading.
//
// Same contract as the non-Windows measurer (ram_measurer_other.go): a pid it
// cannot read is ABSENT, never present with 0; nothing measurable returns nil.

// psapi.dll loads from System32 only (windows.NewLazySystemDLL), the same rule
// and the same reason as pdh.dll in nvidia_pdh_windows.go: a bare-name load
// starts at the application directory, and this DLL runs in the process that
// spawns the model children and holds the gateway mTLS client identity.
var (
	psapiDLL                 = windows.NewLazySystemDLL("psapi.dll")
	procGetProcessMemoryInfo = psapiDLL.NewProc("GetProcessMemoryInfo")
)

// processMemoryCounters mirrors PROCESS_MEMORY_COUNTERS (psapi.h), the buffer
// GetProcessMemoryInfo fills:
//
//	DWORD   cb;                          //  0
//	DWORD   PageFaultCount;              //  4
//	SIZE_T  PeakWorkingSetSize;          //  8
//	SIZE_T  WorkingSetSize;              // 16
//	SIZE_T  QuotaPeakPagedPoolUsage;     // 24
//	SIZE_T  QuotaPagedPoolUsage;         // 32
//	SIZE_T  QuotaPeakNonPagedPoolUsage;  // 40
//	SIZE_T  QuotaNonPagedPoolUsage;      // 48
//	SIZE_T  PagefileUsage;               // 56
//	SIZE_T  PeakPagefileUsage;           // 64   (total 72)
//
// Only Cb (which the caller must set to the structure's size) and
// WorkingSetSize are read or written here, so everything else is blank
// padding that keeps the offsets honest. SIZE_T is pointer-sized, hence
// uintptr, which is also why a 32-bit Windows target fails the assertions
// below rather than mis-reading the struct -- the same intended outcome as
// the PDH structs' (8-byte pointer assumed for amd64 and arm64, the only
// Windows binaries the agent ships).
type processMemoryCounters struct {
	Cb             uint32
	_              [12]byte // PageFaultCount, PeakWorkingSetSize: offsets 4..16
	WorkingSetSize uintptr
	_              [48]byte // QuotaPeakPagedPoolUsage .. PeakPagefileUsage: offsets 24..72
}

// Compile-time layout assertions, in the form and for the reason set out above
// the PDH structs' block in nvidia_pdh_windows.go: `uint(x - N)` and
// `uint(N - x)` together are a compile error unless x == N exactly. The total
// size is pinned because the blank fields cannot be asserted by name, and each
// field that IS named gets its offset and width. A wrong cb is not harmless:
// GetProcessMemoryInfo writes cb bytes, so an over-stated size would let the
// kernel write past the Go struct.
const (
	_ = uint(unsafe.Sizeof(processMemoryCounters{}) - 72)
	_ = uint(72 - unsafe.Sizeof(processMemoryCounters{}))
	_ = uint(unsafe.Offsetof(processMemoryCounters{}.Cb) - 0)
	_ = uint(0 - unsafe.Offsetof(processMemoryCounters{}.Cb))
	_ = uint(unsafe.Sizeof(processMemoryCounters{}.Cb) - 4)
	_ = uint(4 - unsafe.Sizeof(processMemoryCounters{}.Cb))
	_ = uint(unsafe.Offsetof(processMemoryCounters{}.WorkingSetSize) - 16)
	_ = uint(16 - unsafe.Offsetof(processMemoryCounters{}.WorkingSetSize))
	_ = uint(unsafe.Sizeof(processMemoryCounters{}.WorkingSetSize) - 8)
	_ = uint(8 - unsafe.Sizeof(processMemoryCounters{}.WorkingSetSize))
)

// NewRAMMeasurer returns the Windows per-process working-set measurer for
// runtime.Manager.SetRAMMeasurer, or nil when this host cannot support it
// (the psapi export is missing). nil leaves the manager reporting no measured
// RAM, exactly as it behaves with no measurer installed.
func NewRAMMeasurer() func(pids []int) map[int]int {
	// Resolve the one export up front, so a host without it gets NO measurer
	// rather than one that panics on its first call: a LazyProc resolves
	// lazily and panics from Call when the export is absent, which on the
	// manager's measurement goroutine would take the agent down.
	if err := procGetProcessMemoryInfo.Find(); err != nil {
		slog.Debug("windows process RAM measurer unavailable", "proc", procGetProcessMemoryInfo.Name, "err", err)
		return nil
	}
	return measureProcessWorkingSet
}

// measureProcessWorkingSet is the func(pids []int) map[int]int
// NewRAMMeasurer hands out. See NewRAMMeasurer for the metric and contract.
//
// A pid the manager runs as a process_tree "job" root (#424) is charged the
// working set of its whole job -- the root and every descendant still in it
// (measureTreeRAM, process_tree.go); every other pid is charged its own.
//
// A pid it cannot open or read (exited since the manager listed it, or access
// denied) is skipped, and so is one whose working set comes back 0 or rounds
// to under 1 MB: the manager reads a present key as a measurement, and a
// measured 0 means "unknown", not "needs no RAM" -- see runtime.realRAM.
func measureProcessWorkingSet(pids []int) map[int]int {
	return measureTreeRAM(pids, snapshotProcessTrees(), workingSetBytes)
}

// workingSetBytes reads one process's working set in bytes. (0, false) for
// anything that is not a usable reading; none of those is a fault, so none is
// logged above debug level, and this one logs nothing -- the exit race would
// make a per-pid line noise on every beat.
//
// pid <= 0 is rejected before the OS is asked: pid 0 is the System Idle
// Process, whose "memory" is not any managed model's.
func workingSetBytes(pid int) (uint64, bool) {
	if pid <= 0 || pid > math.MaxUint32 {
		return 0, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(h) //nolint:errcheck // status ignored: nothing to do about a failed close

	c := processMemoryCounters{Cb: uint32(unsafe.Sizeof(processMemoryCounters{}))}
	// BOOL return: 0 is failure. On success the kernel has written c.Cb bytes
	// into c, which is why the struct's size is pinned above.
	if r, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&c)), uintptr(c.Cb)); r == 0 {
		return 0, false
	}
	if c.WorkingSetSize == 0 {
		return 0, false // nothing resident: "unknown", not "needs none"
	}
	return uint64(c.WorkingSetSize), true
}
