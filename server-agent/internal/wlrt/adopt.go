// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"log/slog"
	"op-ai-server-agent/internal/wlrt/docker"
	"sort"
)

// labelContainer is the label naming the definition (or per-user instance)
// id of a container the runtime created.
const labelContainer = "op.workload.container"

// adopted is a labelled container that matches the document and runs.
type adopted struct {
	hash  string
	image string
	info  docker.ContainerInfo
}

type adoptResult struct {
	adopted map[string]adopted // by container id
	err     error
}

// beginAdoption begins the startup phase of each backend that has not had
// it yet: the Docker sweep (spec §8.4) and the vm backend's sweep. They run
// independently: each gates the starts on its own backend, so a vm entry
// without volumes never waits for Docker (nor fails with it). An entry with
// volumes waits until both phases are settled (adoptedFor): a stale run of
// its definition on the other backend may still write the volume.
//
// The Docker sweep lists the containers labelled op.workload=1: one whose
// id and spec hash match the applied document and that is running is
// adopted as is; every other one is force-removed with its network.
// Unlabelled containers are never listed, so never touched. A VM is never
// adopted: the vm backend stops every instance an earlier agent left.
//
// A definition with volumes is never adopted: a container of it that
// outlived the previous agent process runs on its vol/ tree with no lease,
// no snapshot loop and no final push, and a later move or delete would
// remove that tree after the grace period. It is stale instead -- stopped
// with grace first (killed when that fails), so what it wrote is complete
// on disk, then removed -- and the next start stages its vol/ tree (the
// directory is kept: keepAreaDir) and pushes it under the volume's lease.
// One that can be neither stopped nor killed fails the attempt. The same
// holds for a per-user instance of such a definition or with volume areas,
// and for a leftover VM of any of them.
func (r *Runtime) beginAdoption() {
	dockerSweep := r.adopt == adoptNone && r.dockerUsable()
	vmSweep := r.vmAdopt == adoptNone && r.vmBackend() != nil
	if !dockerSweep && !vmSweep {
		return
	}
	want, graceful := r.adoptionSets()
	if dockerSweep {
		r.adopt = adoptRunning
		d := r.dockerBE
		// A hung daemon must not hold the entries with volumes (adoptedFor)
		// undecided: past adoptAttemptTimeout the attempt counts as failed
		// until it ends.
		r.cancel(&r.adoptAttemptT)
		r.adoptAttemptT = r.after(adoptAttemptTimeout, func() {
			r.adoptAttemptT = nil
			if r.adopt == adoptRunning && r.dockerErr == "" {
				r.dockerErr = docker.ReasonUnreachable
				r.reconcileAll()
			}
		})
		r.goDocker(func(ctx context.Context) func() {
			res := adoptPipeline(ctx, d, want, graceful)
			return func() { r.adoptDone(res) }
		})
	}
	if vmSweep {
		r.vmAdopt = adoptRunning
		r.sweepVMs(graceful)
	}
}

// adoptionSets are what the Docker sweep adopts (want: id → spec hash) and
// the entries whose leftovers are stopped with grace (graceful, read with
// isGraceful). One predicate, hasVolumes, decides both: an entry with
// volumes -- a definition with volumes, an instance of one, or an instance
// with volume areas -- is never adopted and its leftovers are stopped with
// grace.
func (r *Runtime) adoptionSets() (want map[string]string, graceful map[string]bool) {
	want = make(map[string]string, len(r.ctrs))
	graceful = map[string]bool{}
	for id, c := range r.ctrs {
		if r.hasVolumes(c) {
			graceful[id] = true
			continue // never adopted: see beginAdoption
		}
		if !c.removed && r.block(c) == nil && c.spec.isolation() == IsolationContainer {
			want[id] = c.spec.SpecHash // a vm entry's Docker container is stale
		}
	}
	return want, graceful
}

// isGraceful: a leftover of runtime id rid (a definition's or a per-user
// instance's) is stopped with grace.
func isGraceful(graceful map[string]bool, rid string) bool {
	return graceful[rid] || graceful[definitionOf(rid)]
}

// sweepVMs runs the vm backend's sweep of what an earlier agent left.
func (r *Runtime) sweepVMs(graceful map[string]bool) {
	sw, _ := r.vmBackend().(sweeper)
	r.goDocker(func(ctx context.Context) func() {
		var err error
		if sw != nil {
			err = sw.Sweep(ctx, func(rid string) bool { return isGraceful(graceful, rid) })
		}
		return func() { r.vmSweepDone(err) }
	})
}

// vmSweepDone ends a vm sweep. The vm backend's startup phase is done
// either way: a failed sweep (a leftover it could not remove; it has killed
// what it could not stop gracefully) does not hold back vm entries without
// volumes, and its CIDs stay reserved while its state is on disk. It is not
// settled, though: entries with volumes wait (adoptedFor) until a retry,
// every adoptRetryInterval, succeeds. A retry skips this backend's own
// instances.
func (r *Runtime) vmSweepDone(err error) {
	r.vmAdopt = adoptDone
	if err == nil {
		r.vmSwept = true
		r.reconcileAll()
		return
	}
	if !r.vmSweepWarned && r.ctx.Err() == nil {
		r.vmSweepWarned = true
		slog.Warn("workload: leftover VMs of an earlier agent could not all be swept; entries with volumes wait until a retry succeeds", "code", reasonOf(err))
	}
	r.reconcileAll()
	r.cancel(&r.vmSweepT)
	r.vmSweepT = r.after(adoptRetryInterval, func() {
		r.vmSweepT = nil
		_, graceful := r.adoptionSets()
		r.sweepVMs(graceful)
	})
}

// adoptPipeline adopts what want names and removes every other labelled
// container; one of an entry in graceful (isGraceful) is stopped with grace
// before its removal. One that can be neither stopped nor killed fails the
// attempt (after the other removals): it may still write its volume, so
// Docker is not settled (adoptedFor) until a retry has stopped it.
func adoptPipeline(ctx context.Context, d backend, want map[string]string, graceful map[string]bool) adoptResult {
	list, err := d.ListLabelled(ctx, "op.workload=1")
	if err != nil {
		return adoptResult{err: err}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	res := adoptResult{adopted: map[string]adopted{}}
	var stale []docker.ContainerSummary
	for _, s := range list {
		if !res.tryAdopt(ctx, d, want, s) {
			stale = append(stale, s)
		}
	}
	for _, s := range stale {
		if e := res.removeStale(ctx, d, graceful, s); e != nil {
			err = e
		}
	}
	if err != nil {
		return adoptResult{err: err}
	}
	return res
}

// errStaleNotStopped: a stale container with volumes could be neither
// stopped nor killed.
var errStaleNotStopped = &docker.Error{Reason: docker.ReasonDaemonError}

// removeStale removes the stale container s and, unless a container of its
// id was adopted, its network. A failure leaves both: the next start's
// sweep of that id retries. The error is a container with volumes that is
// still running (errStaleNotStopped).
func (res *adoptResult) removeStale(ctx context.Context, d backend, graceful map[string]bool, s docker.ContainerSummary) error {
	// A force remove, no graceful stop: a stale container belongs to no
	// current spec, and a 10 s grace per container would hold every
	// start behind a long sweep. One with volumes is the exception: its
	// files must be complete when the next start stages them.
	if isGraceful(graceful, s.Labels[labelContainer]) {
		// It may have been frozen for a snapshot when the agent died:
		// thawed first (an unpause of a running container is no error).
		_ = d.Unpause(ctx, s.ID)
		if !stopOrKill(ctx, d, s.ID) {
			return errStaleNotStopped // the adoption retry tries again
		}
	}
	if err := d.Remove(ctx, s.ID); err != nil && docker.ReasonOf(err) != docker.ReasonNotFound {
		return nil // stopped, so harmless: the next start's sweep of that id retries
	}
	id := s.Labels[labelContainer]
	if _, kept := res.adopted[id]; id != "" && !kept {
		_ = d.RemoveNetwork(ctx, docker.NetworkPrefix+id) // gone or still in use: both fine
	}
	return nil
}

// tryAdopt adopts s when it is the first running container for a wanted id
// with the wanted spec hash; false leaves it stale.
func (res *adoptResult) tryAdopt(ctx context.Context, d backend, want map[string]string, s docker.ContainerSummary) bool {
	id, hash := s.Labels[labelContainer], s.Labels["op.workload.spec"]
	if _, dup := res.adopted[id]; id == "" || hash == "" || want[id] != hash || dup {
		return false
	}
	info, err := d.Inspect(ctx, s.ID)
	if err != nil || !info.Running {
		return false
	}
	res.adopted[id] = adopted{hash: hash, image: s.Image, info: info}
	return true
}

func (r *Runtime) adoptDone(res adoptResult) {
	r.cancel(&r.adoptAttemptT)
	if res.err != nil {
		r.adopt = adoptNone
		r.dockerErr = reasonOf(res.err)
		// Any failure: no Docker container can start until a retry
		// succeeds, so no waiter is left hanging and every container says
		// why. vm entries are not held back.
		r.reconcileAll()
		r.cancel(&r.adoptT)
		r.adoptT = r.after(adoptRetryInterval, func() {
			r.adoptT = nil
			r.beginAdoption()
		})
		return
	}
	r.dockerErr = ""
	ids := make([]string, 0, len(res.adopted))
	for id := range res.adopted {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		a := res.adopted[id]
		c := r.ctrs[id]
		if c == nil {
			// Forgotten while the sweep ran: hold it as removed so the
			// reconcile below stops and removes it.
			c = &ctr{id: id, state: StateStopped, since: r.clk.Now(), removed: true}
			r.ctrs[id] = c
		}
		if c.busy || c.dockerID != "" {
			continue
		}
		c.be, c.dockerID, c.hostPort, c.imageDigest = r.dockerBE, a.info.ID, a.info.HostPort, a.info.ImageDigest
		c.runningHash, c.runningImage = a.hash, a.image
		if c.runningHash == c.spec.SpecHash && !c.removed {
			c.runningImage = c.spec.Image
		}
		// The spec it was created from is known only when the hashes match;
		// otherwise its stdout is treated as a stdio stream (never logged)
		// until it is replaced. Its process may have met an initialize
		// already, so the first relay restarts it.
		c.runningStdio = c.runningHash != c.spec.SpecHash || c.removed || isStdio(c.spec)
		c.stdioUsed = true
		r.followLogs(c, nil)
		r.markRunning(c)
	}
	r.adopt = adoptDone
	r.reconcileAll()
}
