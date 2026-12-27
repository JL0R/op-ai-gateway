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
// independently: each gates only the starts on its own backend, so a vm
// entry never waits for Docker (nor fails with it).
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
// The same holds for a per-user instance of such a definition, and for a
// leftover VM of either.
func (r *Runtime) beginAdoption() {
	dockerSweep := r.adopt == adoptNone && r.dockerUsable()
	vmb := r.vmBackend()
	vmSweep := r.vmAdopt == adoptNone && vmb != nil
	if !dockerSweep && !vmSweep {
		return
	}
	want := make(map[string]string, len(r.ctrs))
	graceful := map[string]bool{}
	for id, c := range r.ctrs {
		if c.parent == "" && len(c.spec.Volumes) > 0 {
			graceful[id] = true
			continue // never adopted: see above
		}
		if !c.removed && r.block(c) == nil && c.spec.isolation() == IsolationContainer {
			want[id] = c.spec.SpecHash // a vm entry's Docker container is stale
		}
	}
	if dockerSweep {
		r.adopt = adoptRunning
		d := r.dockerBE
		r.goDocker(func(ctx context.Context) func() {
			res := adoptPipeline(ctx, d, want, graceful)
			return func() { r.adoptDone(res) }
		})
	}
	if vmSweep {
		r.vmAdopt = adoptRunning
		sw, _ := vmb.(sweeper)
		r.goDocker(func(ctx context.Context) func() {
			var err error
			if sw != nil {
				err = sw.Sweep(ctx, func(rid string) bool { return graceful[definitionOf(rid)] })
			}
			return func() { r.vmSweepDone(err) }
		})
	}
}

// vmSweepDone ends the vm backend's startup phase. A failed sweep (a
// leftover it could not remove; it has killed what it could not stop) does
// not hold the vm entries back: its CIDs stay reserved while its state is
// on disk, and the next agent start sweeps it again.
func (r *Runtime) vmSweepDone(err error) {
	if err != nil && r.ctx.Err() == nil {
		slog.Warn("workload: leftover VMs of an earlier agent could not all be swept", "code", reasonOf(err))
	}
	r.vmAdopt = adoptDone
	r.reconcileAll()
}

// adoptPipeline adopts what want names and removes every other labelled
// container; one of a definition in graceful (by definitionOf its id) is
// stopped with grace before its removal.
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
		res.removeStale(ctx, d, graceful, s)
	}
	return res
}

// removeStale removes the stale container s and, unless a container of its
// id was adopted, its network. A failure leaves both: the next start's
// sweep of that id retries.
func (res *adoptResult) removeStale(ctx context.Context, d backend, graceful map[string]bool, s docker.ContainerSummary) {
	// A force remove, no graceful stop: a stale container belongs to no
	// current spec, and a 10 s grace per container would hold every
	// start behind a long sweep. One with volumes is the exception: its
	// files must be complete when the next start stages them.
	if graceful[definitionOf(s.Labels[labelContainer])] {
		// It may have been frozen for a snapshot when the agent died:
		// thawed first (an unpause of a running container is no error).
		_ = d.Unpause(ctx, s.ID)
		if !stopOrKill(ctx, d, s.ID) {
			return // the next start's sweep of that id retries
		}
	}
	if err := d.Remove(ctx, s.ID); err != nil && docker.ReasonOf(err) != docker.ReasonNotFound {
		return // the next start's sweep of that id retries
	}
	id := s.Labels[labelContainer]
	if _, kept := res.adopted[id]; id != "" && !kept {
		_ = d.RemoveNetwork(ctx, docker.NetworkPrefix+id) // gone or still in use: both fine
	}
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
