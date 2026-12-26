// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"maps"
	"op-ai-server-agent/internal/sample"
	"reflect"
	"slices"
)

// publish rebuilds the status snapshot after an owner event and rings the
// transitions doorbell when it changed. Containers being removed are no
// longer specs of the document and are left out, unless their areas are
// still open (the container is stopping, or its final push is pending): the
// gateway reads a container that is gone from a report as a lost instance,
// and the old run still holds its volumes, so it stays reported as stopping
// until its areas are closed.
func (r *Runtime) publish() {
	out := make([]sample.WorkloadContainerStatus, 0, len(r.ctrs))
	instances := r.instanceStatuses()
	closing := r.closingContainers()
	// The time a forgotten container began to close stays the same across
	// publishes, so an unchanged report does not ring the doorbell.
	for id := range r.closingSince {
		if !closing[id] {
			delete(r.closingSince, id)
		}
	}
	for id := range closing {
		if _, ok := r.closingSince[id]; !ok {
			r.closingSince[id] = r.clk.Now()
		}
	}
	for _, id := range r.sortedIDs() {
		c := r.ctrs[id]
		if c.parent != "" {
			continue
		}
		if c.removed {
			if closing[id] {
				out = append(out, sample.WorkloadContainerStatus{ID: id, State: StateStopping, Since: c.since, ImageDigest: c.imageDigest})
				delete(closing, id)
			}
			continue
		}
		delete(closing, id)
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
		for _, in := range instances[c.id] {
			st.Instances = append(st.Instances, sample.WorkloadInstanceStatus{Key: in.key, State: in.state, LastUsed: in.lastUsed, CPUNanos: in.cpuNanos, MemoryBytes: in.memBytes, Sync: in.sync})
		}
		out = append(out, st)
	}
	// A container already forgotten whose areas are still open.
	for _, id := range slices.Sorted(maps.Keys(closing)) {
		out = append(out, sample.WorkloadContainerStatus{ID: id, State: StateStopping, Since: r.closingSince[id]})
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

// closingContainers are the ids of the top-level containers (a definition, or
// the parent of a per-user instance) that have an area set not yet finished.
func (r *Runtime) closingContainers() map[string]bool {
	out := map[string]bool{}
	for _, ia := range r.areas.openSets() {
		if ia.isFinished() {
			continue
		}
		id := ia.parent
		if id == "" {
			id = ia.iid
		}
		out[id] = true
	}
	return out
}

// sameStatus compares two snapshots; withMetrics includes the CPU and memory
// readings.
func sameStatus(a, b []sample.WorkloadContainerStatus, withMetrics bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if !sameInstances(x.Instances, y.Instances, withMetrics) {
			return false
		}
		x.Instances, y.Instances = nil, nil
		if (x.ExitCode == nil) != (y.ExitCode == nil) || (x.ExitCode != nil && *x.ExitCode != *y.ExitCode) {
			return false
		}
		x.ExitCode, y.ExitCode = nil, nil
		if !withMetrics {
			x.CPUNanos, y.CPUNanos, x.MemoryBytes, y.MemoryBytes = 0, 0, 0, 0
		}
		if !reflect.DeepEqual(x, y) {
			return false
		}
	}
	return true
}

// sameInstances compares instance lists; a last-used time moves with every
// request, so like the CPU and memory readings it counts only withMetrics.
func sameInstances(a, b []sample.WorkloadInstanceStatus, withMetrics bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key || a[i].State != b[i].State || a[i].Sync != b[i].Sync || (withMetrics && (!a[i].LastUsed.Equal(b[i].LastUsed) || a[i].CPUNanos != b[i].CPUNanos || a[i].MemoryBytes != b[i].MemoryBytes)) {
			return false
		}
	}
	return true
}
