// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"op-ai-server-agent/internal/wlrt/docker"
	"sync/atomic"
	"testing"

	"github.com/shirou/gopsutil/v4/cpu"
)

func TestHostBusyExcludesIdleAndIOWait(t *testing.T) {
	got := busyNanos(cpu.TimesStat{User: 10, System: 5, Nice: 1, Irq: 1, Softirq: 1, Steal: 2, Idle: 1000, Iowait: 500, Guest: 4})
	if want := uint64(20e9); got != want {
		t.Fatalf("busy = %d, want %d (idle, iowait and double-counted guest time excluded)", got, want)
	}
	if got := busyNanos(cpu.TimesStat{Idle: 5, Iowait: 5}); got != 0 {
		t.Fatalf("all-idle busy = %d, want 0", got)
	}
}

func TestCPUCountersCumulativeInSample(t *testing.T) {
	var host atomic.Uint64
	host.Store(100)
	fd := newFakeDocker()
	h := newHarness(t, fd, func(o *Options) {
		o.HostCPUBusy = func(context.Context) uint64 { return host.Load() }
	})
	h.r.Apply(docOf(wspec("a", modePinned)))
	st := h.waitState("a", StateRunning)
	if st.CPUNanos != 0 || h.r.HostCPUBusyNanos() != 0 {
		t.Fatalf("readings before the first poll: %+v host %d", st, h.r.HostCPUBusyNanos())
	}
	fd.setStats(docker.Stats{CPUTotalNanos: 5_000, MemoryBytes: 1 << 20})
	h.adv(statsInterval)
	h.waitFor("first reading", func() bool {
		s, _ := h.status("a")
		return s.CPUNanos == 5_000 && s.MemoryBytes == 1<<20 && h.r.HostCPUBusyNanos() == 100
	})
	if s, _ := h.status("a"); s.DockerID == "" || s.DockerID != st.DockerID {
		t.Fatalf("docker id = %q, want %q", s.DockerID, st.DockerID)
	}
	fd.setStats(docker.Stats{CPUTotalNanos: 9_000, MemoryBytes: 2 << 20})
	host.Store(250)
	h.adv(statsInterval)
	h.waitFor("second reading, cumulative", func() bool {
		s, _ := h.status("a")
		return s.CPUNanos == 9_000 && h.r.HostCPUBusyNanos() == 250
	})
}

// A metrics-only change updates the snapshot without ringing the doorbell.
func TestCPUReadingDoesNotRingTransitions(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("a", modePinned)))
	h.waitState("a", StateRunning)
	h.settled()
	select {
	case <-h.r.Transitions():
	default:
	}
	fd.setStats(docker.Stats{CPUTotalNanos: 7})
	h.adv(statsInterval)
	h.waitFor("reading", func() bool { s, _ := h.status("a"); return s.CPUNanos == 7 })
	select {
	case <-h.r.Transitions():
		t.Fatal("a CPU reading rang the transitions doorbell")
	default:
	}
}
