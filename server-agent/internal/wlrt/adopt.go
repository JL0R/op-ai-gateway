// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"op-ai-server-agent/internal/wlrt/docker"
	"sort"
)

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

// beginAdoption sweeps the containers labelled op.workload=1 against the
// applied document (spec §8.4): one whose id and spec hash match and that is
// running is adopted as is; every other one is force-removed with its
// network. Unlabelled containers are never listed, so never touched.
func (r *Runtime) beginAdoption() {
	r.adopt = adoptRunning
	want := make(map[string]string, len(r.ctrs))
	for id, c := range r.ctrs {
		if !c.removed && r.block(c) == nil {
			want[id] = c.spec.SpecHash
		}
	}
	d := r.o.Docker
	r.goDocker(func(ctx context.Context) func() {
		res := adoptPipeline(ctx, d, want)
		return func() { r.adoptDone(res) }
	})
}

func adoptPipeline(ctx context.Context, d dockerAPI, want map[string]string) adoptResult {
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
		// A force remove, no graceful stop: a stale container belongs to no
		// current spec, and a 10 s grace per container would hold every
		// start behind a long sweep.
		if err := d.Remove(ctx, s.ID); err != nil && docker.ReasonOf(err) != docker.ReasonNotFound {
			continue // the next start's sweep of that id retries
		}
		id := s.Labels["op.workload.container"]
		if _, kept := res.adopted[id]; id != "" && !kept {
			_ = d.RemoveNetwork(ctx, docker.NetworkPrefix+id) // gone or still in use: both fine
		}
	}
	return res
}

// tryAdopt adopts s when it is the first running container for a wanted id
// with the wanted spec hash; false leaves it stale.
func (res *adoptResult) tryAdopt(ctx context.Context, d dockerAPI, want map[string]string, s docker.ContainerSummary) bool {
	id, hash := s.Labels["op.workload.container"], s.Labels["op.workload.spec"]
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
		// Any failure: nothing can start until a retry succeeds, so no
		// waiter is left hanging and every container says why.
		r.reconcileAll()
		r.cancel(&r.adoptT)
		r.adoptT = r.after(adoptRetryInterval, func() {
			r.adoptT = nil
			if r.adopt == adoptNone {
				r.beginAdoption()
			}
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
		c.dockerID, c.hostPort, c.imageDigest = a.info.ID, a.info.HostPort, a.info.ImageDigest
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
