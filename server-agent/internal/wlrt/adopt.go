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

// labelVolumes ("1") marks a container started for an entry with volumes:
// a stale one is stopped with grace even when no entry of this process
// names its id (a per-user instance with volume areas of an earlier agent).
const labelVolumes = "op.workload.volumes"

// adopted is a labelled container that matches the document and runs.
type adopted struct {
	hash  string
	image string
	info  docker.ContainerInfo
}

type adoptResult struct {
	adopted map[string]adopted // by container id
	// stuck are the stale containers with volumes that could be neither
	// stopped nor killed (Runtime.stuckStale).
	stuck []docker.ContainerSummary
	err   error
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
// One that can be neither stopped nor killed holds the vm entries with
// volumes back until a retry stops it (stuckStale); it fails no attempt.
// The same holds for a per-user instance of such a definition or with
// volume areas (also when this process does not know it: its container is
// labelled labelVolumes), and for a leftover VM of any of them.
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
		// A hung daemon must not hold the vm entries with volumes
		// (adoptedFor) undecided: past adoptAttemptTimeout they read
		// docker_not_usable until the attempt ends. It is no Docker failure
		// (dockerErr): a long but healthy adoption -- every stale container
		// with volumes is stopped with grace, one after the other -- must
		// not fail container entries, which wait for it as they always did.
		// Without a vm backend nothing reads it.
		r.cancel(&r.adoptAttemptT)
		r.adoptTimedOut = false
		if r.vmBackend() != nil {
			r.adoptAttemptT = r.after(adoptAttemptTimeout, func() {
				r.adoptAttemptT = nil
				if r.adopt == adoptRunning {
					r.adoptTimedOut = true
					r.reconcileAll()
				}
			})
		}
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
		r.gcVMImages()
		r.reconcileAll()
		r.collectImages() // the leftover VMs are gone: their images are free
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
// container; one with volumes (isGraceful, or labelled labelVolumes) is
// stopped with grace before its removal. One that can be neither stopped
// nor killed is stuck: it may still write its volume. That fails no
// attempt -- container entries go on as usual (their own start sweeps
// that id) -- but holds the vm entries with volumes back until a retry
// has stopped it (Runtime.stuckStale).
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
		grace := isGraceful(graceful, s.Labels[labelContainer]) || s.Labels[labelVolumes] == "1"
		switch removeStale(ctx, d, grace, s) {
		case staleStuck:
			res.stuck = append(res.stuck, s)
			continue
		case staleLeft:
			continue // the next start's sweep of that id retries
		}
		id := s.Labels[labelContainer]
		if _, kept := res.adopted[id]; id != "" && !kept {
			_ = d.RemoveNetwork(ctx, docker.NetworkPrefix+id) // gone or still in use: both fine
		}
	}
	return res
}

// staleOutcome is what removeStale did with one stale container.
type staleOutcome int

const (
	staleRemoved staleOutcome = iota
	// staleLeft: the remove failed; the next start's sweep of that id
	// retries. One with volumes is stopped by then; one without belongs to
	// no entry with volumes, so it writes none.
	staleLeft
	// staleStuck: one with volumes could be neither stopped nor killed.
	staleStuck
)

// removeStale removes the stale container s, stopped with grace first when
// it has volumes (grace). One without is force-removed: it belongs to no
// current spec, and a 10 s grace per container would hold every start
// behind a long sweep.
func removeStale(ctx context.Context, d backend, grace bool, s docker.ContainerSummary) staleOutcome {
	if grace {
		// Its files must be complete when the next start stages them. It
		// may have been frozen for a snapshot when the agent died: thawed
		// first (an unpause of a running container is no error).
		_ = d.Unpause(ctx, s.ID)
		if !stopOrKill(ctx, d, s.ID) {
			return staleStuck
		}
	}
	if err := d.Remove(ctx, s.ID); err != nil && docker.ReasonOf(err) != docker.ReasonNotFound {
		return staleLeft
	}
	return staleRemoved
}

// stuckDone records the stale containers with volumes that are still
// running after an attempt to stop them, logs each at warn level the first
// time (debug on later retries), and arms the retry while any is left. Only
// vm entries with volumes wait for them (dockerFailed): a container entry's
// own start sweeps its id. Without a vm backend nothing waits, so nothing
// is recorded or retried; each is still logged once at warn level, since it
// may go on writing its volumes.
func (r *Runtime) stuckDone(stuck []docker.ContainerSummary) {
	if r.vmBackend() == nil {
		r.logStuck(stuck, false, "workload: a stale container with volumes could be neither stopped nor killed; it may still write its volumes")
		stuck = nil
	}
	r.stuckStale = stuck
	r.logStuck(stuck, true, "workload: a stale container with volumes could be neither stopped nor killed; vm entries with volumes wait until it is gone")
	r.cancel(&r.stuckT)
	if len(stuck) == 0 || r.ctx.Err() != nil {
		return
	}
	r.stuckT = r.after(adoptRetryInterval, r.retryStuck)
}

// logStuck logs msg for each stuck container: at warn level the first time
// one is seen, and on a later sighting at debug level when debugAgain is
// set (not at all otherwise). Nothing is logged, or recorded as warned,
// once the runtime is closing.
func (r *Runtime) logStuck(stuck []docker.ContainerSummary, debugAgain bool, msg string) {
	if r.ctx.Err() != nil {
		return
	}
	for _, s := range stuck {
		logf := slog.Warn
		if !r.markStuckWarned(s.ID) {
			if !debugAgain {
				continue
			}
			logf = slog.Debug
		}
		logf(msg, "container", s.ID, "entry", s.Labels[labelContainer], "definition", definitionOf(s.Labels[labelContainer]))
	}
}

// markStuckWarned records the stuck container id as warned about and
// reports whether it was not before.
func (r *Runtime) markStuckWarned(id string) bool {
	if r.stuckWarned[id] {
		return false
	}
	if r.stuckWarned == nil {
		r.stuckWarned = map[string]bool{}
	}
	r.stuckWarned[id] = true
	return true
}

// retryStuck (the stuckT timer) tries once more to stop and remove the
// stuck stale containers, then records the ones still left (stuckDone).
func (r *Runtime) retryStuck() {
	r.stuckT = nil
	d, stuck := r.dockerBE, r.stuckStale
	r.goDocker(func(ctx context.Context) func() {
		var left []docker.ContainerSummary
		for _, s := range stuck {
			// The network stays: an entry of that id may use it by now,
			// and its own start recreates it anyway.
			if removeStale(ctx, d, true, s) == staleStuck {
				left = append(left, s)
			}
		}
		return func() {
			r.stuckDone(left)
			r.reconcileAll()
		}
	})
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
	r.adoptTimedOut = false
	if res.err != nil {
		r.adopt = adoptNone
		r.dockerErr = reasonOf(res.err)
		// Any failure: no Docker container can start until a retry
		// succeeds, so no waiter is left hanging and every container says
		// why. vm entries are held back only when they have volumes
		// (dockerFailed).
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
	r.stuckDone(res.stuck)
	r.reconcileAll()
	// The stale containers are gone: the store's images they ran are free.
	r.collectImages()
}
