// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"op-ai-server-agent/internal/wlrt/docker"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
)

// statsTimeout bounds one container's one-shot stats read.
const statsTimeout = 8 * time.Second

// busyNanos is the host's cumulative busy CPU time: everything but idle and
// iowait (total - idle - iowait). Guest time is already inside User on the
// platforms that report it, so it is not added again.
func busyNanos(t cpu.TimesStat) uint64 {
	busy := t.User + t.System + t.Nice + t.Irq + t.Softirq + t.Steal
	if busy <= 0 {
		return 0
	}
	return uint64(busy * float64(time.Second))
}

// hostCPUBusyNanos reads the aggregate CPU times (0 = no reading).
func hostCPUBusyNanos(ctx context.Context) uint64 {
	ts, err := cpu.TimesWithContext(ctx, false)
	if err != nil || len(ts) == 0 {
		return 0
	}
	return busyNanos(ts[0])
}

// HostCPUBusyNanos is the host's cumulative busy CPU time as of the last
// stats round (0 = no reading yet).
func (r *Runtime) HostCPUBusyNanos() uint64 { return r.hostBusy.Load() }

// pollStats starts one off-loop read of the host's busy CPU time and of every
// running container's cumulative CPU and memory (owner only). Each result is
// posted back; a read for a Docker container that has since gone is dropped.
func (r *Runtime) pollStats() {
	host := r.o.HostCPUBusy
	if host == nil {
		host = hostCPUBusyNanos
	}
	r.goDocker(func(ctx context.Context) func() {
		v := host(ctx)
		return func() {
			if v > 0 {
				r.hostBusy.Store(v)
			}
		}
	})
	d := r.o.Docker
	if d == nil {
		return
	}
	for _, id := range r.sortedIDs() {
		c := r.ctrs[id]
		if c.dockerID == "" || c.state != StateRunning || c.busy || c.statsBusy {
			continue
		}
		c.statsBusy = true
		dockerID := c.dockerID
		r.goDocker(func(ctx context.Context) func() {
			ctx, cancel := context.WithTimeout(ctx, statsTimeout)
			defer cancel()
			st, err := d.Stats(ctx, dockerID)
			return func() { r.statsDone(c, dockerID, st, err) }
		})
	}
}

func (r *Runtime) statsDone(c *ctr, dockerID string, st docker.Stats, err error) {
	c.statsBusy = false
	if err != nil || c.dockerID != dockerID {
		return // keep the last reading; a hiccup is not a reset
	}
	c.statsID, c.cpuNanos, c.memBytes = dockerID, st.CPUTotalNanos, st.MemoryBytes
}
