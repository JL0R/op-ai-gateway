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
// until its areas are closed. The same holds for a container of the
// document whose own run ended (crashed, failed, backed off, stopped) while
// its area set has not finished: the gateway reads a crash as a lost
// instance and breaks its volume leases, which would cut the final push
// short, so it is reported as stopping until the set finished (pushed, or
// given up at the grace period) and only then in its real state. While its
// own set's final push is failing, such a container (of the document,
// removed or forgotten) carries sync final_push_failed: the reason a moved
// container's new server waits for the volume's lease.
func (r *Runtime) publish() {
	out := make([]sample.WorkloadContainerStatus, 0, len(r.ctrs))
	instances := r.instanceStatuses()
	staleParents := r.staleInstanceParents()
	closing, ownClosing, ownFailing := r.closingContainers()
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
				out = append(out, sample.WorkloadContainerStatus{ID: id, State: StateStopping, Since: c.since, ImageDigest: c.imageDigest, Sync: failingSync(ownFailing[id])})
				delete(closing, id)
			}
			continue
		}
		delete(closing, id)
		st := sample.WorkloadContainerStatus{
			ID: c.id, State: c.state, Reason: c.reason, Since: c.since,
			Restarts: c.restarts, ImageDigest: c.imageDigest, DockerID: c.dockerID,
			Sync: failingSync(ownFailing[id]), RunningImage: c.runningImage,
			// A new spec waits for the container's quiet moment, or an
			// instance still runs its definition's old one (ApplyWhenIdle).
			SwitchPending: c.pending != nil || staleParents[c.id],
		}
		if c.reason == ReasonVolumeLeased {
			st.LeaseHolderServer = c.leaseHolderServer
		}
		if c.spec.isolation() == IsolationVM {
			st.Isolation = IsolationVM
		}
		if c.exitCode != nil {
			v := *c.exitCode
			st.ExitCode = &v
		}
		if ownClosing[id] && !stateActive(c.state) {
			st.State = StateStopping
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
		out = append(out, sample.WorkloadContainerStatus{ID: id, State: StateStopping, Since: r.closingSince[id], Sync: failingSync(ownFailing[id])})
	}
	r.statusMu.Lock()
	r.publishImages()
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
// the parent of a per-user instance) that have an area set not yet finished;
// own are those among them whose own run (not an instance's) has one, and
// failing those among own whose set's final push was made and failed (it is
// retried); a set never pushed because its container could not be stopped
// is not failing.
func (r *Runtime) closingContainers() (all, own, failing map[string]bool) {
	all, own, failing = map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, ia := range r.areas.openSets() {
		if ia.isFinished() {
			continue
		}
		id := ia.parent
		if id == "" {
			id = ia.iid
			own[id] = true
			if ia.pushFailing() {
				failing[id] = true
			}
		}
		all[id] = true
	}
	return all, own, failing
}

// failingSync is a container's sync code: final_push_failed while its own
// set's final push is failing.
func failingSync(failing bool) string {
	if failing {
		return codeFinalPushFailed
	}
	return ""
}

// stateActive reports whether a container in state runs or is on its way
// up or down (the gateway's active states).
func stateActive(state string) bool {
	switch state {
	case StatePulling, StateStarting, StateRunning, StateStopping:
		return true
	}
	return false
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
