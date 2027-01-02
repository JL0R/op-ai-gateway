// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"sort"
	"time"
)

// Per-user instances (Workload Containers §4.5). A per_user MCP container is
// not run itself: each user gets an instance of its definition, addressed as
// /c/<id>/u/<key>/…, created on demand and never listed in the document. An
// instance is an ordinary owner-side ctr under the id <id>-u-<key> (its
// Docker container and network are therefore op-wl-<id>-u-<key>), so
// admission, the idle stop, adoption, logs and stats treat it like any other
// container. It differs in three ways: it is on_demand and never pinned or
// protected; its environment comes from the request that creates it (held in
// memory only, masked in its logs); and it vanishes from the table as soon as
// it stops, so the next request meets "no instance" and must bring the
// environment again.

// WorkloadTypeMCP is the workload_type of a container MCP server;
// WorkloadTypeAgent that of an agent: a stdio container that is always
// per-instance (one instance per agent session, keyed like a per-user one).
const (
	WorkloadTypeMCP   = "mcp"
	WorkloadTypeAgent = "agent"
)

// ReasonInstanceLimit: a per_user container is at max_instances and no
// instance is idle. ReasonInstanceStopping: the instance asked for is being
// stopped (evicted or its spec changed); retry shortly.
const (
	ReasonInstanceLimit    = "instance_limit"
	ReasonInstanceStopping = "instance_stopping"
)

// defaultMaxInstances applies when the document carries no max_instances.
const defaultMaxInstances = 20

// ErrInstanceEnvRequired: the per-user instance does not exist and the
// request brought no environment to create it with.
var ErrInstanceEnvRequired = errors.New("workload instance environment required")

// instanceKeyRe is the shape of an instance key: 24 lower-case hex digits.
var instanceKeyRe = regexp.MustCompile(`^[0-9a-f]{24}$`)

// instanceNameRe is the shape of an instance's runtime id (<id>-u-<key>); a
// document container may not use it.
var instanceNameRe = regexp.MustCompile(`-u-[0-9a-f]{24}$`)

// envNameRe is what an environment variable of an instance may be called.
var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// ValidInstanceKey reports whether key has the shape of an instance key.
func ValidInstanceKey(key string) bool { return instanceKeyRe.MatchString(key) }

// ValidInstanceEnvName reports whether name may be an instance variable.
func ValidInstanceEnvName(name string) bool { return envNameRe.MatchString(name) }

// ValidInstanceEnvValue reports whether value may be an instance variable's
// value: no NUL or other control character except tab, newline and carriage
// return (Docker refuses a NUL, and a multi-line key is legitimate).
func ValidInstanceEnvValue(value string) bool {
	for _, c := range value {
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' || c == 0x7f {
			return false
		}
	}
	return true
}

// InstanceID is the id of the instance key of container id.
func InstanceID(id, key string) string { return id + "-u-" + key }

// RouteInfo is what the router needs to know about a document container
// to route a request to it: its workload_type, its transport and whether it
// is a per_user definition. The zero value is an unknown id.
type RouteInfo struct {
	WorkloadType string
	Transport    string
	PerUser      bool
}

// Route is container id's RouteInfo, read in one owner round trip.
func (r *Runtime) Route(id string) RouteInfo {
	var info RouteInfo
	r.call(func() {
		if c := r.ctrs[id]; c != nil && !c.removed && c.parent == "" {
			info = RouteInfo{WorkloadType: c.spec.WorkloadType, Transport: c.spec.Transport, PerUser: c.spec.PerUser}
		}
	})
	return info
}

// EnsureInstance is Ensure for the per-user instance key of container id. env
// (nil = the request carried none) is used only to create a missing instance:
// an existing one ignores it, a missing one without it answers
// ErrInstanceEnvRequired. areas (X-OP-Instance-Areas) are likewise only used
// to create an instance, and only with AreasDir set: an agent instance's
// working copies, or a per-user instance's volumes, are opened and mounted
// before its container is created. A definition with volumes never starts an
// instance whose request lacks one of them (volume_unavailable). The owner
// serializes the lookup and the creation, so concurrent first requests for
// one key create one instance.
func (r *Runtime) EnsureInstance(ctx context.Context, id, key string, env map[string]string, areas []InstanceArea) (string, func(), error) {
	return r.await(ctx, InstanceID(id, key), func(w *waiter) { r.ensureInstance(id, key, env, areas, w) })
}

// ensureInstance is EnsureInstance on the owner.
func (r *Runtime) ensureInstance(id, key string, env map[string]string, areas []InstanceArea, w *waiter) {
	iid := InstanceID(id, key)
	if c := r.ctrs[iid]; c != nil {
		if c.instanceStopping() {
			w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: ReasonInstanceStopping}}
			return
		}
		r.ensure(iid, w) // the header is ignored for an existing instance
		return
	}
	p := r.ctrs[id]
	if p == nil || p.removed || p.parent != "" || !p.spec.PerUser {
		w.reply <- ensureResult{release: noop, err: ErrNotFound}
		return
	}
	if b := r.block(p); b != nil {
		w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: b.unavailable}}
		return
	}
	if !isStdio(p.spec) && (p.spec.Port == nil || *p.spec.Port <= 0) {
		w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: ReasonNoPort}}
		return
	}
	if r.dockerFailed(p) {
		w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: ReasonDockerNotUsable}}
		return
	}
	if r.vmFailed(p) {
		w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: ReasonVMNotUsable}}
		return
	}
	if env == nil {
		w.reply <- ensureResult{release: noop, err: ErrInstanceEnvRequired}
		return
	}
	areas = instanceAreasFor(p.spec, areas, r.o.AreasDir != "")
	if !volumesCovered(p.spec.Volumes, areas) {
		// A declared volume without its area: never start without it.
		w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: ReasonVolumeUnavailable}}
		return
	}
	if r.volumeHeldBySibling(id, iid, areas) {
		// Another instance of the definition (the same user under an older
		// instance key) has one of these volumes: it stops first -- its
		// final push, clean mark and lease release -- and the caller
		// retries once it is down.
		w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: ReasonInstanceStopping}}
		return
	}
	if err := r.makeRoom(p); err != nil {
		w.reply <- ensureResult{release: noop, err: err}
		return
	}
	spec := instanceSpec(p.spec, key, env)
	c := &ctr{id: iid, parent: id, key: key, spec: spec, state: StateStopped, since: r.clk.Now(), lastUsed: r.clk.Now()}
	if len(areas) > 0 {
		c.areaSpecs = areas
		c.areaWait = r.claimAreaDir(iid)
	}
	r.ctrs[iid] = c
	r.logs.configure(iid, spec.Secrets, spec.RegistryAuth)
	r.ensure(iid, w)
}

// volumeHeldBySibling reports whether another instance of definition id
// than iid holds a volume area of areas, and begins its stop when it runs
// (on the owner). The volume areas are the user's, so two instances of one
// user never write one volume at a time.
func (r *Runtime) volumeHeldBySibling(id, iid string, areas []InstanceArea) bool {
	want := map[string]bool{}
	for _, a := range areas {
		if a.Kind == AreaKindVolume {
			want[a.AreaID] = true
		}
	}
	if len(want) == 0 {
		return false
	}
	held := false
	for _, o := range r.ctrs {
		if o.parent != id || o.id == iid || !slices.ContainsFunc(o.areaSpecs, func(a InstanceArea) bool { return a.Kind == AreaKindVolume && want[a.AreaID] }) {
			continue
		}
		held = true
		if !o.removed {
			o.removed = true
			r.reconcile(o)
		}
	}
	return held
}

// instanceAreasFor is what an instance of definition def is created with of
// the areas its request carried: nothing without an areas directory; an
// agent's instance every area; any other per-user instance (an MCP server)
// its volumes only.
func instanceAreasFor(def ContainerSpec, areas []InstanceArea, haveDir bool) []InstanceArea {
	if !haveDir || len(areas) == 0 {
		return nil
	}
	if def.WorkloadType == WorkloadTypeAgent {
		return areas
	}
	return volumeEntries(areas)
}

// volumeEntries are the volume entries of areas (nil without one): all an
// MCP server's instance takes from X-OP-Instance-Areas.
func volumeEntries(areas []InstanceArea) []InstanceArea {
	var out []InstanceArea
	for _, a := range areas {
		if a.Kind == AreaKindVolume {
			out = append(out, a)
		}
	}
	return out
}

// instanceStopping reports whether instance c is on its way out: removed, or
// in a stop pipeline (idle stop, exit or crash, a failed start). Every stop
// of an instance ends in its removal (stopDone), so a request meeting one is
// answered instance_stopping at once rather than queued: a queued waiter
// would only learn, once the stop ends, that the instance is gone.
func (c *ctr) instanceStopping() bool {
	return c.removed || c.busy && (c.state == StateStopping || c.state == StateCrashed)
}

// instanceSpec derives an instance's spec from its definition: on_demand,
// never protected, and with env added as secrets (so they are masked in
// logs and never printed). A name the definition already sets (env or
// secret) keeps the definition's value: the header cannot override it.
func instanceSpec(def ContainerSpec, key string, env map[string]string) ContainerSpec {
	s := def
	s.ID = InstanceID(def.ID, key)
	s.Name = def.Name + "-u-" + key
	s.Mode, s.AdminState, s.PerUser = modeOnDemand, "", false
	// The instance's volumes are its own areas (X-OP-Instance-Areas), never
	// the definition's settings-only entries.
	s.Volumes = nil
	s.Env = make(map[string]string, len(def.Env))
	for k, v := range def.Env {
		s.Env[k] = v
	}
	s.Secrets = make(map[string]string, len(def.Secrets)+len(env))
	for k, v := range def.Secrets {
		s.Secrets[k] = v
	}
	for k, v := range env {
		if _, taken := def.Env[k]; taken {
			continue
		}
		if _, taken := def.Secrets[k]; taken {
			continue
		}
		s.Secrets[k] = v
	}
	return s
}

// makeRoom is nil when a new instance of p fits under max_instances. Every
// instance counts until its container is gone, an evicted one included. At the
// limit the least recently used idle instance is stopped and the caller gets
// instance_stopping (retry once it is down); with none idle it gets
// instance_limit.
func (r *Runtime) makeRoom(p *ctr) error {
	limit := p.spec.MaxInstances
	if limit <= 0 {
		limit = defaultMaxInstances
	}
	total, stopping, idle := r.instanceCensus(p)
	if total < limit {
		return nil
	}
	if stopping {
		return ErrUnavailable{Reason: ReasonInstanceStopping}
	}
	if idle == nil {
		return ErrUnavailable{Reason: ReasonInstanceLimit}
	}
	idle.removed = true
	r.reconcile(idle)
	return ErrUnavailable{Reason: ReasonInstanceStopping}
}

// instanceCensus counts the instances of p (an evicted one included), says
// whether one is stopping, and picks the least recently used idle one (ties:
// the lowest id), nil when none is idle.
func (r *Runtime) instanceCensus(p *ctr) (total int, stopping bool, idle *ctr) {
	for _, c := range r.ctrs {
		if c.parent != p.id {
			continue
		}
		total++
		if c.removed {
			stopping = true
			continue
		}
		if !c.idleInstance() {
			continue
		}
		if idle == nil || c.usedBefore(idle) {
			idle = c
		}
	}
	return total, stopping, idle
}

// idleInstance reports a running instance with no call, pin or waiter.
func (c *ctr) idleInstance() bool {
	return c.state == StateRunning && c.quiet()
}

// staleInstance: c is an instance still on an older spec hash than its
// definition's (kept while in use under ApplyWhenIdle, dropStaleInstances).
func (r *Runtime) staleInstance(c *ctr) bool {
	if c.parent == "" {
		return false
	}
	p := r.ctrs[c.parent]
	return p != nil && !p.removed && p.spec.SpecHash != c.spec.SpecHash
}

// staleInstanceParents are the definitions with an instance (not on its way
// out) still on an older spec hash: a switch is pending for them.
func (r *Runtime) staleInstanceParents() map[string]bool {
	out := map[string]bool{}
	for _, c := range r.ctrs {
		if !c.removed && r.staleInstance(c) {
			out[c.parent] = true
		}
	}
	return out
}

// usedBefore orders instances by last use, then by id.
func (c *ctr) usedBefore(o *ctr) bool {
	return c.lastUsed.Before(o.lastUsed) || (c.lastUsed.Equal(o.lastUsed) && c.id < o.id)
}

// dropStaleInstances removes the instances whose definition is gone, changed
// (a new spec hash) or no longer per_user: they cannot keep a spec the
// gateway no longer holds, and their environment is not kept to restart them.
// Under ApplyWhenIdle an instance of a changed definition that is up and in
// use goes only once it is quiet: until then it serves its user on the old
// spec, and switchWhenQuiet removes it in its first quiet moment.
func (r *Runtime) dropStaleInstances() {
	for _, id := range r.sortedIDs() {
		c := r.ctrs[id]
		if c == nil || c.parent == "" || c.removed {
			continue
		}
		p := r.ctrs[c.parent]
		gone := p == nil || p.removed || !p.spec.PerUser
		if !gone && p.spec.SpecHash != c.spec.SpecHash && p.spec.Apply == ApplyWhenIdle && c.holdsOldSpec() {
			continue
		}
		if gone || p.spec.SpecHash != c.spec.SpecHash {
			c.removed = true
			// A changed definition still serves: its waiters retry and get
			// a fresh instance of the new spec.
			var err error = ErrUnavailable{Reason: ReasonInstanceStopping}
			if gone {
				err = ErrNotFound
			}
			r.failWaiters(c, err)
		}
	}
}

// instanceStatuses lists the live instances of each parent, by key.
func (r *Runtime) instanceStatuses() map[string][]instanceStatus {
	out := map[string][]instanceStatus{}
	for _, c := range r.ctrs {
		if c.parent == "" || c.removed {
			continue
		}
		in := instanceStatus{key: c.key, state: c.state, lastUsed: c.lastUsed}
		if c.dockerID != "" && c.statsID == c.dockerID {
			in.cpuNanos, in.memBytes = c.cpuNanos, c.memBytes
		}
		out[c.parent] = append(out[c.parent], in)
	}
	// An instance whose copies still wait for their final push is reported
	// with sync final_push_failed, as stopped once it is gone.
	for _, ia := range r.areas.pendingSets() {
		if ia.parent == "" {
			continue
		}
		listed := false
		for i := range out[ia.parent] {
			if out[ia.parent][i].key == ia.key {
				out[ia.parent][i].sync, listed = codeFinalPushFailed, true
			}
		}
		if !listed {
			out[ia.parent] = append(out[ia.parent], instanceStatus{key: ia.key, state: StateStopped, sync: codeFinalPushFailed})
		}
	}
	for _, l := range out {
		sort.Slice(l, func(i, j int) bool { return l[i].key < l[j].key })
	}
	return out
}

// finalPushOutcome is a stop's answer for instance iid: ok, unless its area
// working copies still wait for their final push.
func (r *Runtime) finalPushOutcome(iid string, ok error) error {
	if r.areas.pendingFor(iid) {
		return ErrUnavailable{Reason: ReasonFinalPushFailed}
	}
	return ok
}

type instanceStatus struct {
	key, state, sync   string
	lastUsed           time.Time
	cpuNanos, memBytes uint64
}

// StopInstance stops and removes the instance key of container id on request
// (an agent session ended): an open stdio relay is closed, the Docker
// container and network are removed, and the call returns once the instance is
// gone from the table. ErrNotFound: there is no such instance (a second call
// after the first finished). An instance already on its way out is waited for.
// An instance whose area working copies could not make their final push yet
// is ErrUnavailable final_push_failed instead, gone or not: the caller must
// not take its stop as the end of the copies.
func (r *Runtime) StopInstance(ctx context.Context, id, key string) error {
	iid := InstanceID(id, key)
	gone := make(chan struct{})
	found := false
	if !r.call(func() {
		c := r.ctrs[iid]
		if c == nil || c.parent != id {
			return
		}
		found = true
		c.goneWaiters = append(c.goneWaiters, gone)
		if !c.removed {
			c.removed = true
			r.shutRelay(c)
			r.failWaiters(c, ErrUnavailable{Reason: ReasonInstanceStopping})
			r.reconcile(c)
		}
	}) {
		return ErrUnavailable{Reason: ReasonAgentOffline}
	}
	if !found {
		return r.finalPushOutcome(iid, ErrNotFound)
	}
	select {
	case <-gone:
		return r.finalPushOutcome(iid, nil)
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done:
		return ErrUnavailable{Reason: ReasonAgentOffline}
	}
}
