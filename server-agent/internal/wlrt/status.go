// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"op-ai-server-agent/internal/sample"
)

// publish rebuilds the status snapshot after an owner event and rings the
// transitions doorbell when it changed. Containers being removed are no
// longer specs of the document and are left out.
func (r *Runtime) publish() {
	out := make([]sample.WorkloadContainerStatus, 0, len(r.ctrs))
	for _, id := range r.sortedIDs() {
		c := r.ctrs[id]
		if c.removed {
			continue
		}
		st := sample.WorkloadContainerStatus{
			ID: c.id, State: c.state, Reason: c.reason, Since: c.since,
			Restarts: c.restarts, ImageDigest: c.imageDigest, DockerID: c.dockerID,
		}
		if c.exitCode != nil {
			v := *c.exitCode
			st.ExitCode = &v
		}
		if c.dockerID != "" && c.statsID == c.dockerID {
			st.CPUNanos, st.MemoryBytes = c.cpuNanos, c.memBytes
		}
		out = append(out, st)
	}
	r.statusMu.Lock()
	changed := !sameStatus(r.status, out, false)
	// A new CPU or memory reading alone updates the snapshot but does not
	// ring the doorbell: the next sample carries it anyway.
	if changed || !sameStatus(r.status, out, true) {
		r.status = out
	}
	r.statusMu.Unlock()
	if changed {
		select {
		case r.transitions <- struct{}{}:
		default:
		}
	}
}

// sameStatus compares two snapshots; withMetrics includes the CPU and memory
// readings.
func sameStatus(a, b []sample.WorkloadContainerStatus, withMetrics bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if (x.ExitCode == nil) != (y.ExitCode == nil) || (x.ExitCode != nil && *x.ExitCode != *y.ExitCode) {
			return false
		}
		x.ExitCode, y.ExitCode = nil, nil
		if !withMetrics {
			x.CPUNanos, y.CPUNanos, x.MemoryBytes, y.MemoryBytes = 0, 0, 0, 0
		}
		if x != y {
			return false
		}
	}
	return true
}
