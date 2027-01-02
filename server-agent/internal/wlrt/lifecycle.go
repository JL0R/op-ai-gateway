// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"errors"
	"io"
	"op-ai-server-agent/internal/wlrt/docker"
	"slices"
	"time"
)

// ctr is one container's owner-side state.
type ctr struct {
	id    string
	spec  ContainerSpec
	state string
	// reason is the stable code shown with state.
	reason string
	// leaseHolderServer is, while reason is volume_leased, the server id of
	// the volume lease's holder that refused the start ("" = unknown).
	leaseHolderServer string
	since             time.Time
	restarts          int
	exitCode          *int

	// be is the backend the current (or last) attempt runs on, set at its
	// start or adoption; after a failed start, the backend holding its
	// leftover (swept there before a start on another backend). The Docker
	// container (or VM instance) this runtime holds for the spec ("" =
	// none), the spec hash and image it was created from, and its published
	// port.
	be           backend
	dockerID     string
	runningHash  string
	runningImage string
	imageDigest  string
	hostPort     int
	// runningStdio: the Docker container was created as a stdio container
	// (its stdout is the JSON-RPC stream, never log output).
	runningStdio bool
	// leftover: a container or network may remain from a failed cleanup;
	// the next stop pipeline sweeps by label. foreign: a leftover remains
	// on a backend c no longer runs on (a start could not sweep it there);
	// sweepForeign retries it in the background.
	leftover bool
	foreign  backend

	// busy: a start or stop pipeline is in flight; gen invalidates the
	// results of earlier attempts and probes.
	busy        bool
	gen         uint64
	healthBusy  bool
	inspectBusy bool

	admitWait bool      // waiting in starting/admission_wait
	admitDue  time.Time // when that wait times out
	restart   bool      // start again after the current stop (spec hash change)
	removed   bool      // no longer in the document: stop, clean up, forget
	// pending is the document's spec under a new spec hash, applied
	// when_idle: it waits for c's first quiet moment (switchWhenQuiet)
	// while c keeps the spec its container runs. nil when none.
	pending *ContainerSpec

	// attemptStarted: the latest attempt got as far as a started Docker
	// container (a retry after it counts as a restart; a container that
	// never ran, e.g. after an admission timeout, does not).
	attemptStarted bool
	// pullAccum is the total time spent in pulling, pullSince when the
	// current pulling spell began: a waiter's deadline is extended by it.
	pullAccum time.Duration
	pullSince time.Time

	failures int    // crash/start-failure streak (backoff exponent)
	failKind string // StateCrashed or StateStartFailed: the state a lapsed backoff settles in

	stopWhy stopWhy

	// logCancel ends the log follower of the current Docker container.
	follower *logFollower
	// prevTail closes once the previous follower ended and its stop events
	// were recorded; the next follower records its started event after it.
	prevTail chan struct{}
	// exitEvent: the container exited on its own with exitCode (nil =
	// unknown); its exited event is recorded when the stop settles.
	exitEvent     bool
	exitEventCode *int
	// cpuNanos and memBytes are the last stats reading of the Docker
	// container statsID; statsBusy: a read is in flight.
	cpuNanos, memBytes uint64
	statsID            string
	statsBusy          bool

	// parent and key mark a per-user instance (instances.go): parent is the
	// definition's id, key the instance key. Both "" for a document container.
	parent, key string

	// The stdio relay (stdio_relay.go): the open relay, whether the current
	// process has been attached before (the next relay restarts it), and
	// relay restarts in flight (an exit seen meanwhile is the restart's).
	// relayEpoch moves when a relay restart begins and when it ends: an
	// inspect issued in another epoch may have seen the restart's stop, so
	// its reading is dropped.
	relay           *stdioRelay
	stdioUsed       bool
	stdioRestarting int
	relayEpoch      uint64

	pins     int
	lastUsed time.Time
	waiters  []*waiter

	// goneWaiters are closed when c leaves the table (StopInstance).
	goneWaiters []chan struct{}

	// The area working copies of an agent instance (areas.go): the areas
	// it was created with (memory only), the deletion of a previous
	// instance's directory its start waits for, and the open copies.
	areaSpecs []InstanceArea
	areaWait  <-chan struct{}
	areaSet   *instanceAreas
	// volumeDir: a single-instance container opened volumes in its own
	// directory below AreasDir; it gets the grace period once the
	// container leaves the document.
	volumeDir bool

	startupT, healthT, stableT, backoffT, sweepT *tref
}

// stopWhy says what a stop pipeline settles in: a plain stop (state stopped
// with reason) or a failure (backoff).
type stopWhy struct {
	reason  string
	failure bool
	kind    string // StateCrashed or StateStartFailed when failure
}

// addrOf is where c's running container serves its port, on its backend.
func (r *Runtime) addrOf(c *ctr) string { return r.backendOf(c).Addr(c.dockerID, c.hostPort) }

func (c *ctr) protected() bool {
	// A per_user definition runs no container of its own: only instances do.
	return (c.spec.Mode == modePinned || c.spec.AdminState == adminForceRun) && !c.spec.PerUser
}

func (c *ctr) startupTimeout() time.Duration {
	s := c.spec.StartupTimeoutSeconds
	if s <= 0 {
		s = defaultStartSecs
	}
	return time.Duration(s) * time.Second
}

func (c *ctr) idleTimeout() time.Duration {
	s := c.spec.IdleTimeoutSeconds
	if s <= 0 {
		s = defaultIdleSecs
	}
	return time.Duration(s) * time.Second
}

// setState records a state (since moves only when the state changes).
func (r *Runtime) setState(c *ctr, state, reason string) {
	prev := c.state
	if prev != state {
		now := r.clk.Now()
		c.since = now
		switch {
		case state == StatePulling:
			c.pullSince = now
		case prev == StatePulling:
			c.pullAccum += now.Sub(c.pullSince)
		}
	}
	c.state, c.reason = state, reason
	if reason != ReasonVolumeLeased {
		c.leaseHolderServer = ""
	}
	if prev == StatePulling && state != StatePulling {
		// The pull credit is final now: re-time every waiter's deadline.
		for _, w := range c.waiters {
			r.armWaiter(c, w)
		}
	}
}

// pullTotal is the container's cumulative pulling time at now.
func (c *ctr) pullTotal(now time.Time) time.Duration {
	if c.state == StatePulling {
		return c.pullAccum + now.Sub(c.pullSince)
	}
	return c.pullAccum
}

// blocked describes why a container may not run at all.
type blocked struct {
	state, reason, unavailable string
}

func (r *Runtime) block(c *ctr) *blocked {
	if c.parent != "" {
		// An instance is held to its definition's admin state, which is not
		// part of the spec hash and so never recreates it.
		if p := r.ctrs[c.parent]; p != nil {
			if b := r.block(p); b != nil {
				return b
			}
		}
	}
	if r.o.GOOS == "windows" {
		return &blocked{StateNotPermitted, ReasonUnsupportedOS, ReasonNotPermitted}
	}
	if len(c.spec.Volumes) > 0 && (r.o.AreasDir == "" || r.o.NoVolumes) {
		// A volume needs an area working copy, and an agent that may read
		// and own the container's files: never run without them.
		return &blocked{StateNotPermitted, ReasonVolumesUnsupported, ReasonNotPermitted}
	}
	if ok, reason := ImagePermitted(c.spec.Image, r.o.AllowedImages, r.o.AllowGatewayImages); !ok {
		return &blocked{StateNotPermitted, reason, ReasonNotPermitted}
	}
	if onReservedHost(c.spec.Image) && !canonicalDelivered(c.spec.Image) {
		// The reserved host in another spelling (case, a port) or without
		// a valid name and digest: no copy can ever deliver it, and it is
		// never pulled.
		return &blocked{StateNotPermitted, ReasonImageRefInvalid, ReasonNotPermitted}
	}
	if b := r.blockIsolation(c.spec.isolation()); b != nil {
		return b
	}
	if c.spec.AdminState == adminForceStop {
		return &blocked{StateStopped, ReasonForceStopped, ReasonForceStopped}
	}
	if c.spec.Mode == modeManual && c.spec.AdminState != adminForceRun {
		// manual runs only under force_running: administratively stopped.
		return &blocked{StateStopped, ReasonManual, ReasonForceStopped}
	}
	return nil
}

// blockIsolation is why a spec of isolation iso may not run here: a
// container entry where only VMs may run (the local workload_require_vm or
// the document's isolation policy vm: the stricter side wins; a policy the
// agent does not know counts as vm, see policyRequiresVM), a vm entry
// without a vm backend or on one that is not usable (its kind reason), a
// container entry without a Docker client, and an isolation the agent does
// not know (refused rather than run with a weaker one).
func (r *Runtime) blockIsolation(iso string) *blocked {
	if iso != IsolationVM && (r.o.RequireVM || policyRequiresVM(r.isolationPolicy)) {
		return &blocked{StateNotPermitted, ReasonVMRequired, ReasonNotPermitted}
	}
	switch iso {
	case IsolationVM:
		vm := r.vmBackend()
		if vm == nil {
			return &blocked{StateNotPermitted, ReasonVMNotEnabled, ReasonNotPermitted}
		}
		if reason := vm.Usable(); reason != "" {
			return &blocked{StateStopped, reason, ReasonNotPermitted}
		}
	case IsolationContainer:
		if r.o.Docker == nil {
			return &blocked{StateStopped, ReasonDockerNotUsable, ReasonDockerNotUsable}
		}
	default:
		return &blocked{StateNotPermitted, ReasonNotPermitted, ReasonNotPermitted}
	}
	return nil
}

// reconcile moves c one step towards what the document wants. It is called
// after every event that may change the answer and is idempotent.
func (r *Runtime) reconcile(c *ctr) {
	if c.busy {
		return // re-run when the pipeline reports back
	}
	r.switchWhenQuiet(c)
	b := r.block(c)
	if c.dockerID != "" {
		r.reconcileRunning(c, b)
		return
	}
	if c.leftover && (c.removed || b != nil) {
		r.retryLeftoverSweep(c, b)
		return
	}
	if c.removed {
		r.forget(c)
		return
	}
	if b != nil {
		r.holdBlocked(c, b)
		return
	}
	if r.dockerFailed(c) && c.dockerID == "" && !c.busy {
		// The adoption sweep failed: no Docker container can start until
		// it succeeds.
		// An engine whose API range the client cannot speak is named as
		// such; every other failure reads docker_not_usable.
		reason := ReasonDockerNotUsable
		if r.dockerErr == docker.ReasonAPIVersionUnsupported {
			reason = docker.ReasonAPIVersionUnsupported
		}
		r.setState(c, StateStopped, reason)
		r.failWaiters(c, ErrUnavailable{Reason: ReasonDockerNotUsable})
		return
	}
	if r.vmFailed(c) {
		// The same for an entry with volumes while the vm sweep fails.
		r.setState(c, StateStopped, ReasonVMNotUsable)
		r.failWaiters(c, ErrUnavailable{Reason: ReasonVMNotUsable})
		return
	}
	if c.state == StateNotPermitted || (c.state == StateStopped && (c.reason == ReasonForceStopped || c.reason == ReasonManual || c.reason == ReasonDockerNotUsable || c.reason == ReasonVMNotUsable || c.reason == docker.ReasonAPIVersionUnsupported)) {
		r.setState(c, StateStopped, "")
	}
	if c.backoffT != nil {
		return // the backoff (or start_failed retry) timer decides
	}
	r.admitIfWanted(c)
}

// reconcileRunning is reconcile for a c with a Docker container: it stops
// one that was removed, is blocked (b) or runs an outdated spec.
func (r *Runtime) reconcileRunning(c *ctr, b *blocked) {
	switch {
	case c.removed:
		r.beginStop(c, stopWhy{})
	case b != nil:
		r.beginStop(c, stopWhy{reason: b.reason})
	case c.runningHash != c.spec.SpecHash:
		r.beginStop(c, stopWhy{})
	}
}

// retryLeftoverSweep is reconcile for a c whose failed cleanup left
// something behind while nothing will start (whose pipeline would sweep it):
// it retries the sweep on its timer.
func (r *Runtime) retryLeftoverSweep(c *ctr, b *blocked) {
	if c.sweepT != nil {
		return
	}
	reason := ""
	if b != nil {
		reason = b.reason
	}
	r.beginStop(c, stopWhy{reason: reason})
}

// holdBlocked is reconcile for a blocked c without a Docker container: no
// timer, no pending admission, its blocked state, and every waiter failed.
func (r *Runtime) holdBlocked(c *ctr, b *blocked) {
	r.cancel(&c.backoffT)
	r.cancel(&c.startupT)
	c.admitWait, c.restart = false, false
	r.setState(c, b.state, b.reason)
	r.failWaiters(c, ErrUnavailable{Reason: b.unavailable})
}

// admitIfWanted is the last step of reconcile: a c that is protected, has
// waiters or a pending restart is admitted once the startup phase of its
// backend is done; any other c drops a pending admission.
func (r *Runtime) admitIfWanted(c *ctr) {
	if !(c.protected() || len(c.waiters) > 0 || c.restart) {
		if c.parent != "" {
			// An instance nobody waits for (its caller left) is dropped.
			c.removed, c.admitWait = true, false
			r.cancel(&c.startupT)
			r.reconcile(c)
			return
		}
		if c.admitWait {
			c.admitWait = false
			r.cancel(&c.startupT)
			r.setState(c, StateStopped, "")
		}
		return
	}
	if !r.adoptedFor(c) {
		return // never start before the leftovers are adopted or removed
	}
	r.tryAdmit(c)
}

// adoptedFor: the startup phase of the backend c runs on is done (the
// Docker adoption for a container entry, the vm sweep for a vm entry), and,
// when c has volumes, both backends' phases are settled. A stale run of
// the same definition on the other backend (an isolation switched across
// an agent restart) may still write its volume until that backend's phase
// has stopped it: settled is a phase that succeeded, or a backend absent
// from the start; a failed or timed-out attempt is not. An entry without
// volumes never waits on the other backend.
func (r *Runtime) adoptedFor(c *ctr) bool {
	own := r.adopt == adoptDone
	if c.spec.isolation() == IsolationVM {
		own = r.vmAdopt == adoptDone
	}
	if !own || !r.hasVolumes(c) {
		return own
	}
	if c.spec.isolation() == IsolationVM && len(r.stuckStale) > 0 {
		return false // a stale container with volumes still runs (dockerFailed)
	}
	return r.dockerSettled() && r.vmSettled()
}

// beginStart runs the start pipeline for an admitted c.
func (r *Runtime) beginStart(c *ctr) {
	if c.failures > 0 && c.attemptStarted {
		c.restarts++
	}
	c.attemptStarted = false
	c.busy, c.healthBusy, c.inspectBusy = true, false, false
	c.gen++
	gen := c.gen
	c.restart = false
	r.setState(c, StateStarting, "")
	spec := c.spec
	// The container and its network are both named op-wl-<id>: Docker keeps
	// container and network names in separate namespaces, and the client
	// refuses any network mode that is not op-wl-<id>.
	network := docker.NetworkPrefix + c.id
	c.runningHash, c.runningImage, c.runningStdio = spec.SpecHash, spec.Image, isStdio(spec)
	be := r.backendFor(spec)
	var leftoverOn backend
	if old := r.backendOf(c); c.leftover && old != nil && old.Kind() != be.Kind() {
		// The leftover of a failed cleanup is on the backend that made it:
		// swept there before this attempt starts on another one.
		leftoverOn = old
	}
	if f := c.foreign; f != nil {
		// A leftover an earlier start could not sweep on another backend:
		// this start tries again (its own backend's sweep covers it when
		// it is the same one).
		c.foreign = nil
		if f.Kind() != be.Kind() {
			leftoverOn = f
		}
	}
	c.be = be
	id := c.id
	image := pulledKey{be.Kind(), spec.Image}
	progress := func(pulling bool) {
		r.post(func() {
			if !pulling {
				r.pulled[image] = true
			}
			if c.gen != gen || !c.busy {
				return
			}
			if pulling {
				r.setState(c, StatePulling, "")
			} else {
				r.setState(c, StateStarting, "")
			}
		})
	}
	syncing := func(on bool) {
		// Pulling the area working copies counts like an image pull: the
		// waiters' deadlines are extended by it.
		r.post(func() {
			if c.gen != gen || !c.busy {
				return
			}
			if on {
				r.setState(c, StatePulling, "")
			} else {
				r.setState(c, StateStarting, "")
			}
		})
	}
	job := startJob{
		id: id, network: network, image: spec.Image, auth: spec.RegistryAuth, spec: spec, stdio: isStdio(spec),
		progress: progress, policy: r.policyMounts, leftoverOn: leftoverOn, leftoverStrict: r.hasVolumes(c), volumes: r.hasVolumes(c),
		imageRemoval: r.imageRemovals[image], foreignSweep: r.foreignSweeps[id],
	}
	if be.Kind() == IsolationVM && r.vmGC != nil {
		job.imageGC = r.vmGC
	}
	if onReservedHost(spec.Image) {
		job.images = r.o.Images
	}
	areas, wait := c.areaSpecs, c.areaWait
	if c.parent == "" && len(spec.Volumes) > 0 && r.o.AreasDir != "" {
		// A single-instance container's volumes, from the document.
		areas, wait = documentVolumeAreas(spec), r.claimAreaDir(id)
		c.volumeDir = true
	}
	if len(areas) > 0 {
		c.areaWait = nil
		parent, key := c.parent, c.key
		job.areas = func(ctx context.Context) (*instanceAreas, error) {
			if wait != nil {
				select {
				case <-wait: // the previous instance's directory is gone
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			syncing(true)
			defer syncing(false)
			return r.openAreas(ctx, id, parent, key, areas)
		}
		job.mounts = r.o.areaMounts
	}
	r.goDocker(func(ctx context.Context) func() {
		res := startPipeline(ctx, be, job)
		return func() { r.startDone(c, gen, res) }
	})
}

type startResult struct {
	// be is the backend the attempt ran on (the one holding the leftover
	// when its sweep failed).
	be       backend
	dockerID string
	info     docker.ContainerInfo
	err      error
	// stderr is a stdio container's stderr attach, made before the start
	// so the log misses nothing of the process (nil when none).
	stderr io.ReadCloser
	// areas are the instance's open area working copies (nil when none).
	areas *instanceAreas
	// foreign is the other backend still holding a leftover of this id
	// that the attempt could not sweep (nil when none).
	foreign backend
}

// closeStderr releases an attach the result will not hand on.
func (res *startResult) closeStderr() {
	if res.stderr != nil {
		_ = res.stderr.Close()
		res.stderr = nil
	}
}

// startJob is what startPipeline needs, captured on the owner: the
// container id, its network, the image with its registry auth, the spec the
// create config is built from, progress (posts the pulling state back to
// the owner), the instance's areas to open (nil when none) with the mount
// policy, mounts (tests only) replacing the areas' mounts, leftoverOn, the
// other backend holding a leftover of this id (nil when none) with
// leftoverStrict (a failed sweep there fails the start: the entry has
// volumes), images, the image store a storage-delivered image is created
// from (set only for one), and the waits before anything else:
// imageRemoval, a removal of the image on this backend, and foreignSweep,
// a background sweep of this id's leftover on another backend, each still
// in flight (nil when none).
type startJob struct {
	id, network    string
	image, auth    string
	spec           ContainerSpec
	stdio          bool
	progress       func(pulling bool)
	areas          func(ctx context.Context) (*instanceAreas, error)
	policy         func(mounts []docker.Mount) error
	mounts         func(mounts []docker.Mount) []docker.Mount
	leftoverOn     backend
	leftoverStrict bool
	volumes        bool // the entry has volumes: its container is labelled labelVolumes
	imageRemoval   <-chan struct{}
	// imageGC is the vm backend's image collection in flight (gcVMImages).
	imageGC      <-chan struct{}
	foreignSweep <-chan struct{}
	images       ImageStore
}

// startPipeline (off the owner): sweep leftovers of this id (first on the
// other backend holding one), open and pull the instance's area working
// copies, check their mounts against the mount policy, recreate the network,
// create (pulling on a missing image), start and inspect. A removal of the
// image decided before this start is waited for first, so it never takes
// the image between this start's pull and its create.
func startPipeline(ctx context.Context, d backend, job startJob) startResult {
	id, network := job.id, job.network
	if err := awaitBeforeStart(ctx, job); err != nil {
		return startResult{be: d, err: err}
	}
	foreign, failedOn, err := sweepLeftovers(ctx, d, job)
	if err != nil {
		return startResult{be: failedOn, err: err, foreign: foreign}
	}
	res := startResult{be: d, foreign: foreign}
	var mounts []docker.Mount
	if res.areas, mounts, res.err = openMounts(ctx, job); res.err != nil {
		return res
	}
	cfg := BuildCreateConfig(job.spec, network, 0, mounts)
	if job.volumes {
		cfg.Labels[labelVolumes] = "1"
	}
	labels := map[string]string{"op.workload": "1", "op.workload.container": id}
	if _, err := d.CreateNetwork(ctx, network, labels); err != nil {
		res.err = err
		return res
	}
	dockerID, err := createOrPull(ctx, d, job, cfg)
	if err != nil {
		res.err = err
		return res
	}
	res.dockerID = dockerID
	if err := bindAreas(ctx, d, res.areas, dockerID); err != nil {
		res.err = err
		return res
	}
	if job.stdio {
		// Best effort: without it the follower attaches after the start.
		if rc, aerr := d.AttachStderr(ctx, dockerID); aerr == nil {
			res.stderr = rc
		}
	}
	if err := d.Start(ctx, dockerID); err != nil {
		res.closeStderr()
		res.err = err
		return res
	}
	info, err := d.Inspect(ctx, dockerID)
	if err != nil {
		res.closeStderr()
		res.err = err
		return res
	}
	res.info = info
	return res
}

// awaitBeforeStart waits for the image removal, the vm image collection and
// the foreign sweep in flight (each when set); err is ctx's once it ends
// first.
func awaitBeforeStart(ctx context.Context, job startJob) error {
	for _, wait := range []<-chan struct{}{job.imageRemoval, job.imageGC, job.foreignSweep} {
		if wait == nil {
			continue
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// sweepLeftovers sweeps the leftovers of the job's id, first on the other
// backend holding one (job.leftoverOn), then on d. A failed sweep on the
// other backend fails the start only when leftoverStrict; otherwise that
// backend is returned as foreign (swept later). On a failure, failedOn is
// the backend the failing sweep ran on.
func sweepLeftovers(ctx context.Context, d backend, job startJob) (foreign, failedOn backend, err error) {
	if job.leftoverOn != nil {
		if err := sweep(ctx, job.leftoverOn, job.id, job.network); err != nil {
			if job.leftoverStrict {
				return nil, job.leftoverOn, err
			}
			// Without volumes the leftover cannot share state with this
			// run: the start goes on, and the leftover is swept later
			// (sweepForeign). A vm entry never fails on Docker.
			foreign = job.leftoverOn
		}
	}
	if err := sweep(ctx, d, job.id, job.network); err != nil {
		return foreign, d, err
	}
	return foreign, nil, nil
}

// openMounts opens the instance's areas (when any) and returns them with
// their mounts (replaced by job.mounts when set), checked against the mount
// policy (when set). The areas are returned even when the policy refuses
// the mounts, so the caller still releases them.
func openMounts(ctx context.Context, job startJob) (*instanceAreas, []docker.Mount, error) {
	var ia *instanceAreas
	var mounts []docker.Mount
	if job.areas != nil {
		var err error
		if ia, err = job.areas(ctx); err != nil {
			return nil, nil, err
		}
		mounts = ia.mounts
		if job.mounts != nil {
			mounts = job.mounts(mounts)
		}
	}
	if job.policy != nil {
		if err := job.policy(mounts); err != nil {
			return ia, mounts, err
		}
	}
	return ia, mounts, nil
}

// createOrPull creates the container; on a missing image it pulls the image
// (reporting the pulling state through job.progress) and creates again. A
// Docker container of a storage-delivered image is created from the image
// store instead and never pulled (createDelivered); the vm backend resolves
// such an image from its local disk source (its Pull), in state starting.
func createOrPull(ctx context.Context, d backend, job startJob, cfg docker.CreateConfig) (string, error) {
	if d.Kind() == IsolationContainer && onReservedHost(job.image) {
		return createDelivered(ctx, d, job, cfg)
	}
	dockerID, err := d.Create(ctx, job.network, cfg)
	if docker.ReasonOf(err) != docker.ReasonNotFound {
		return dockerID, err
	}
	// A delivered image on the vm backend resolves from its local disk
	// source: no pulling state, and it is not recorded as pulled, so
	// maybeRemoveImage leaves it to the image store.
	pulling := !onReservedHost(job.image)
	if pulling {
		job.progress(true)
	}
	if err := d.Pull(ctx, job.image, job.auth); err != nil {
		return "", err
	}
	if pulling {
		job.progress(false)
	}
	return d.Create(ctx, job.network, cfg)
}

// bindAreas ties the areas (when any) to the created container; their
// volumes then take the image's numeric user, before the start.
func bindAreas(ctx context.Context, d backend, areas *instanceAreas, dockerID string) error {
	if areas == nil {
		return nil
	}
	areas.setContainer(d, dockerID)
	if !areas.hasVolumes() {
		return nil
	}
	info, err := d.Inspect(ctx, dockerID)
	if err != nil {
		return err
	}
	areas.ownVolumes(info.User)
	return nil
}

// armForeignSweep retries the sweep of c's leftover on the backend c no
// longer runs on (c.foreign) after adoptRetryInterval, until it succeeds.
// It stops once c runs on that backend again (its own pipelines sweep
// there) or another entry of the id replaced c; a start of the id waits
// for a sweep in flight (startJob.foreignSweep), so it never removes what
// that start creates.
func (r *Runtime) armForeignSweep(c *ctr) {
	r.after(adoptRetryInterval, func() { r.sweepForeign(c) })
}

func (r *Runtime) sweepForeign(c *ctr) {
	f := c.foreign
	if f == nil || r.foreignSweeps[c.id] != nil {
		return
	}
	if cur := r.ctrs[c.id]; (cur != nil && cur != c) || (c.be != nil && c.be.Kind() == f.Kind()) {
		c.foreign = nil
		return
	}
	id := c.id
	done := make(chan struct{})
	r.foreignSweeps[id] = done
	r.goDocker(func(ctx context.Context) func() {
		err := sweep(ctx, f, id, docker.NetworkPrefix+id)
		close(done)
		return func() {
			delete(r.foreignSweeps, id)
			switch {
			case c.foreign != f:
				// A start took it over meanwhile.
			case err == nil:
				c.foreign = nil
			default:
				r.armForeignSweep(c)
			}
		}
	})
}

// sweep removes every container labelled with this id and the id's network;
// "not found" is success.
func sweep(ctx context.Context, d dockerAPI, id, network string) error {
	list, err := d.ListLabelled(ctx, "op.workload.container="+id)
	if err != nil {
		return err
	}
	for _, s := range list {
		if err := d.Remove(ctx, s.ID); err != nil && docker.ReasonOf(err) != docker.ReasonNotFound {
			return err
		}
	}
	if err := d.RemoveNetwork(ctx, network); err != nil && docker.ReasonOf(err) != docker.ReasonNotFound {
		return err
	}
	return nil
}

func reasonOf(err error) string {
	var refused startRefusal
	if errors.As(err, &refused) {
		return refused.reason
	}
	if reason := docker.ReasonOf(err); reason != "" {
		return reason
	}
	return docker.ReasonDaemonError
}

// refusalHolderServer is the lease holder's server id of a volume_leased
// start refusal, "" for any other error.
func refusalHolderServer(err error) string {
	if refused, ok := errors.AsType[startRefusal](err); ok {
		return refused.holderServer
	}
	return ""
}

func (r *Runtime) startDone(c *ctr, gen uint64, res startResult) {
	if res.foreign != nil {
		c.foreign = res.foreign
		r.armForeignSweep(c)
	}
	if c.gen != gen {
		res.closeStderr()
		r.dropAreas(res.areas, res.be, res.dockerID)
		return
	}
	c.busy = false
	if res.areas != nil {
		c.areaSet = res.areas
	}
	if res.err != nil {
		res.closeStderr()
		reason := reasonOf(res.err)
		// The stop pipeline sweeps where the attempt left something.
		c.be, c.dockerID, c.leftover = res.be, res.dockerID, true
		c.leaseHolderServer = refusalHolderServer(res.err)
		r.failWaiters(c, startErr(reason))
		r.beginStop(c, stopWhy{reason: reason, failure: true, kind: StateStartFailed})
		return
	}
	c.dockerID, c.hostPort, c.imageDigest, c.leftover = res.dockerID, res.info.HostPort, res.info.ImageDigest, false
	c.attemptStarted, c.stdioUsed = true, false
	r.followLogs(c, res.stderr)
	if res.areas != nil && res.areas.volumeLeaseLost() {
		// A volume's lease was lost while the container started.
		r.failWaiters(c, ErrUnavailable{Reason: ReasonVolumeLeaseLost})
		r.beginStop(c, stopWhy{reason: ReasonVolumeLeaseLost, failure: true, kind: StateCrashed})
		return
	}
	if c.removed || r.block(c) != nil || c.runningHash != c.spec.SpecHash {
		r.reconcile(c)
		return
	}
	if !res.info.Running {
		// Exited at once (before the inspect): a failed start with its exit
		// code, not a missing port.
		r.exited(c, res.info, StateStartFailed)
		return
	}
	if c.runningStdio || c.spec.Port == nil || *c.spec.Port <= 0 {
		// Nothing to probe (no port, or a stdio process): running once
		// Docker says so.
		r.markRunning(c)
		return
	}
	if c.hostPort == 0 {
		r.failWaiters(c, ErrUnavailable{Reason: ReasonNoPort})
		r.beginStop(c, stopWhy{reason: ReasonNoPort, failure: true, kind: StateStartFailed})
		return
	}
	c.startupT = r.after(c.startupTimeout(), func() { c.startupT = nil; r.readinessTimedOut(c, gen) })
	r.probe(c)
}

// probe runs one health check off the owner; a failed one is retried after
// healthInterval while c is starting.
func (r *Runtime) probe(c *ctr) {
	if c.healthBusy || c.state != StateStarting || c.busy || c.dockerID == "" {
		return
	}
	c.healthBusy = true
	gen, addr, path := c.gen, r.addrOf(c), c.spec.HealthPath
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		ok := r.health(r.ctx, addr, path)
		r.post(func() {
			if c.gen != gen {
				return
			}
			c.healthBusy = false
			if c.state != StateStarting || c.busy {
				return
			}
			if ok {
				r.markRunning(c)
				return
			}
			c.healthT = r.after(healthInterval, func() { c.healthT = nil; r.probe(c) })
		})
	}()
}

func (r *Runtime) markRunning(c *ctr) {
	r.cancel(&c.startupT)
	r.cancel(&c.healthT)
	r.setState(c, StateRunning, "")
	c.lastUsed = r.clk.Now()
	r.cancel(&c.stableT)
	c.stableT = r.after(stableRunThreshold, func() { c.stableT = nil; c.failures = 0 })
	r.serveWaiters(c)
	r.settleWhenQuiet(c) // up with nobody to serve: a pending spec takes over
}

func (r *Runtime) readinessTimedOut(c *ctr, gen uint64) {
	if c.gen != gen || c.busy || c.state != StateStarting {
		return
	}
	r.failWaiters(c, ErrStartTimeout)
	r.beginStop(c, stopWhy{reason: ReasonStartTimeout, failure: true, kind: StateStartFailed})
}

// beginStop runs the stop pipeline: stop with grace, remove, sweep the id's
// labelled leftovers and its network.
func (r *Runtime) beginStop(c *ctr, why stopWhy) {
	r.cancel(&c.startupT)
	r.cancel(&c.healthT)
	r.cancel(&c.stableT)
	c.admitWait = false
	r.shutRelay(c)
	c.busy = true
	c.gen++
	gen := c.gen
	c.stopWhy = why
	switch {
	case why.failure && why.kind == StateCrashed:
		r.setState(c, StateCrashed, why.reason)
	default:
		r.setState(c, StateStopping, why.reason)
	}
	d, id, dockerID := r.backendOf(c), c.id, c.dockerID
	network := docker.NetworkPrefix + c.id
	areas := c.areaSet
	if areas != nil {
		areas.setContainer(d, dockerID)
	}
	closeAreas := func(ctx context.Context, stopped bool) { r.closeAreas(ctx, areas, stopped) }
	quiesce := func() {
		if areas != nil {
			areas.stopVolumeLoops()
		}
	}
	r.goDocker(func(ctx context.Context) func() {
		err := stopPipeline(ctx, d, id, dockerID, network, quiesce, closeAreas)
		return func() { r.stopDone(c, gen, err) }
	})
}

// stopPipeline ends the volumes' snapshot loops (quiesce: no pause or
// interval push meets the stop), stops the container, lets the area working
// copies make their final push (closeAreas) while nothing writes to them any
// more, and
// only then removes the container and sweeps the id's leftovers. The copies
// never push while the container may still write: a stop that fails is
// followed by a kill, and when that fails too, the push waits for the
// removal; a container that is not even removed leaves the copies pending
// (closeAreas with stopped false), pushed once it is gone.
func stopPipeline(ctx context.Context, d dockerAPI, id, dockerID, network string, quiesce func(), closeAreas func(ctx context.Context, stopped bool)) error {
	quiesce()
	var first error
	keep := func(err error) {
		if err != nil && first == nil && docker.ReasonOf(err) != docker.ReasonNotFound {
			first = err
		}
	}
	gone := func(err error) bool { return err == nil || docker.ReasonOf(err) == docker.ReasonNotFound }
	stopped := dockerID == ""
	if !stopped {
		// A stop or kill that fails is not an error of its own: the removal
		// below decides whether anything is left over.
		stopped = gone(d.Stop(ctx, dockerID, stopGrace))
		if !stopped {
			stopped = gone(d.Kill(ctx, dockerID))
		}
	}
	if stopped {
		closeAreas(ctx, true)
	}
	if dockerID != "" {
		err := d.Remove(ctx, dockerID)
		keep(err)
		if !stopped && gone(err) {
			stopped = true
			closeAreas(ctx, true)
		}
	}
	if !stopped {
		closeAreas(ctx, false)
	}
	keep(sweep(ctx, d, id, network))
	return first
}

func (r *Runtime) stopDone(c *ctr, gen uint64, err error) {
	if c.gen != gen {
		return
	}
	c.busy = false
	if c.parent != "" {
		c.removed = true // an instance that stopped is gone: its environment is not kept
	}
	c.areaSet = nil // the copies made their final push in the pipeline, or retry it on their own
	image := c.runningImage
	c.dockerID, c.runningHash, c.runningImage, c.hostPort = "", "", "", 0
	c.runningStdio, c.stdioUsed = false, false
	c.leftover = err != nil
	why := c.stopWhy
	c.stopWhy = stopWhy{}
	exitEvent, exitCode := c.exitEvent, c.exitEventCode
	c.exitEvent, c.exitEventCode = false, nil
	id := c.id
	lg := r.logs.current(id)
	r.stopFollow(c, func() {
		switch {
		case exitEvent:
			r.logs.eventOn(id, lg, eventExited, exitCode)
		case !why.failure:
			r.logs.eventOn(id, lg, eventStopped, nil)
		}
	})
	switch {
	case why.failure && !c.removed:
		r.enterBackoff(c, why.kind, why.reason)
	default:
		r.setState(c, StateStopped, why.reason)
	}
	r.maybeRemoveImage(r.backendOf(c), image)
	r.collectImages() // the image it ran may be the store's and no longer wanted
	if c.leftover {
		// Docker refused part of the cleanup: a later sweep (this timer, or
		// the next start's own) collects it, never a tight retry loop.
		r.cancel(&c.sweepT)
		c.sweepT = r.after(adoptRetryInterval, func() {
			c.sweepT = nil
			if r.ctrs[c.id] == c {
				r.reconcile(c)
			}
		})
	}
	r.reconcile(c)
	r.retryAdmissions()
}

// enterBackoff counts a failure and waits the escalating delay.
func (r *Runtime) enterBackoff(c *ctr, kind, reason string) {
	c.failures++
	c.failKind = kind
	r.setState(c, StateBackoff, reason)
	r.cancel(&c.backoffT)
	c.backoffT = r.after(backoffDelayFor(c.failures), func() { c.backoffT = nil; r.backoffFire(c) })
}

// backoffDelayFor is the runtime manager's schedule (internal/runtime
// backoffDelayFor): backoffBase doubling per failure, capped at backoffCap.
func backoffDelayFor(failures int) time.Duration {
	d := backoffBase
	for i := 1; i < failures && d < backoffCap; i++ {
		d *= 2
	}
	if d > backoffCap {
		d = backoffCap
	}
	return d
}

func (r *Runtime) backoffFire(c *ctr) {
	if r.ctrs[c.id] != c {
		return
	}
	if c.state == StateBackoff && !(c.protected() || len(c.waiters) > 0 || c.restart) {
		r.setState(c, c.failKind, c.reason)
	}
	r.reconcile(c)
}

// monitor inspects the containers that should be up and handles an exit.
func (r *Runtime) monitor() {
	for _, id := range r.sortedIDs() {
		r.inspect(r.ctrs[id])
	}
}

// inspect looks at c's Docker container once, off the owner, when it should
// be up and no other look or pipeline is in flight.
func (r *Runtime) inspect(c *ctr) {
	if c.dockerID == "" || c.busy || c.inspectBusy || (c.state != StateRunning && c.state != StateStarting) {
		return
	}
	c.inspectBusy = true
	gen, epoch, d, dockerID := c.gen, c.relayEpoch, r.backendOf(c), c.dockerID
	r.goDocker(func(ctx context.Context) func() {
		info, err := d.Inspect(ctx, dockerID)
		return func() { r.inspected(c, gen, epoch, info, err) }
	})
}

func (r *Runtime) inspected(c *ctr, gen, epoch uint64, info docker.ContainerInfo, err error) {
	if c.gen != gen {
		return
	}
	c.inspectBusy = false
	if c.busy || c.stdioRestarting > 0 || epoch != c.relayEpoch || (c.state != StateRunning && c.state != StateStarting) {
		return // (a relay restart briefly stops the process: not an exit)
	}
	if err != nil && docker.ReasonOf(err) != docker.ReasonNotFound {
		return // Docker hiccup: look again next time
	}
	if err == nil && info.Running {
		return
	}
	if err != nil {
		info = docker.ContainerInfo{ExitCode: -1} // vanished: no exit code to report
	}
	kind := StateCrashed
	if c.state == StateStarting {
		kind = StateStartFailed
	}
	r.exited(c, info, kind)
}

// exited handles a container that stopped on its own: record the exit code
// (-1 = unknown, not recorded), answer waiters, clean up, back off.
func (r *Runtime) exited(c *ctr, info docker.ContainerInfo, kind string) {
	reason := ReasonExited
	if info.ExitCode >= 0 {
		code := info.ExitCode
		c.exitCode = &code
	}
	if info.OOMKilled {
		reason = ReasonOOMKilled
	}
	c.exitEvent, c.exitEventCode = true, c.exitCodeIf(info.ExitCode)
	r.failWaiters(c, ErrStartTimeout)
	r.beginStop(c, stopWhy{reason: reason, failure: true, kind: kind})
}

// exitCodeIf is code as a pointer, nil when unknown (negative).
func (c *ctr) exitCodeIf(code int) *int {
	if code < 0 {
		return nil
	}
	return &code
}

// scanIdle applies what waits for a quiet container (switchWhenQuiet) and
// stops on_demand containers idle for their idle timeout with no pin
// (in-flight request or open connection) and no waiter.
func (r *Runtime) scanIdle() {
	now := r.clk.Now()
	for _, id := range r.sortedIDs() {
		c := r.ctrs[id]
		if c == nil || r.settleWhenQuiet(c) {
			continue // (forgotten meanwhile, or switched)
		}
		if c.state != StateRunning || c.busy || c.protected() || c.spec.Mode != modeOnDemand {
			continue
		}
		if c.pins > 0 || len(c.waiters) > 0 || now.Sub(c.lastUsed) < c.idleTimeout() {
			continue
		}
		r.beginStop(c, stopWhy{reason: ReasonIdle})
	}
}

// pulledKey is an image pulled on the backend of one kind: Docker's image
// store and the vm backend's prepared images are separate.
type pulledKey struct{ kind, image string }

// maybeRemoveImage removes image on be once this runtime pulled it there and
// no current spec on be's kind and no container held on be references it.
// Images it did not pull are never touched, and an image both backends
// pulled is removed on each separately. A start of the image on be that
// begins before the removal is done waits for it (startJob.imageRemoval).
// On the vm backend, an image a created instance uses is refused there too
// (image_in_use).
func (r *Runtime) maybeRemoveImage(be backend, image string) {
	if be == nil || image == "" {
		return
	}
	key := pulledKey{be.Kind(), image}
	if !r.pulled[key] {
		return
	}
	for _, c := range r.ctrs {
		if !c.removed && c.spec.Image == image && c.spec.isolation() == key.kind {
			return
		}
		if n := c.pending; n != nil && n.Image == image && n.isolation() == key.kind {
			return // the image a pending switch starts
		}
		if held := r.backendOf(c); c.runningImage == image && held != nil && held.Kind() == key.kind {
			return
		}
	}
	delete(r.pulled, key)
	done := make(chan struct{})
	r.imageRemovals[key] = done
	r.goDocker(func(ctx context.Context) func() {
		_ = be.RemoveImage(ctx, image) // best effort; in use or gone is fine
		close(done)
		return func() {
			if r.imageRemovals[key] == done {
				delete(r.imageRemovals, key)
			}
		}
	})
}

// forget drops a removed container that holds nothing any more.
func (r *Runtime) forget(c *ctr) {
	r.cancel(&c.startupT)
	r.cancel(&c.healthT)
	r.cancel(&c.stableT)
	r.cancel(&c.backoffT)
	r.cancel(&c.sweepT)
	r.failWaiters(c, ErrNotFound)
	r.stopFollow(c, nil)
	if c.parent != "" {
		r.retainInstanceLog(c)
	} else {
		r.logs.forget(c.id)
	}
	delete(r.ctrs, c.id)
	if len(c.areaSpecs) > 0 || c.volumeDir {
		// The instance's working copies stay for the grace period (a pending
		// one was cancelled when it was created).
		c.areaSpecs, c.volumeDir = nil, false
		r.scheduleAreaDelete(c.id)
	}
	if c.parent == "" && len(c.spec.Volumes) > 0 && c.removed {
		// The definition left the document: the volumes its instances kept
		// past the grace period go with it now.
		r.sweepRetained()
	}
	for _, g := range c.goneWaiters {
		close(g)
	}
	c.goneWaiters = nil
	for _, be := range []backend{r.dockerBE, r.vmBackend()} {
		r.maybeRemoveImage(be, c.spec.Image)
	}
	r.collectImages()
	if c.parent == "" && c.removed && c.spec.isolation() == IsolationVM {
		// Its image may have been prepared by an earlier agent process,
		// which maybeRemoveImage never touches.
		r.gcVMImages()
	}
}

// gcVMImages collects the vm backend's images that no current vm entry, no
// instance held on the vm backend and no held image of the document
// (Document.HeldImages: a next or rollback image prepared ahead) names,
// including those an earlier agent process prepared (vm.Backend.GCImages;
// it never removes an image a created VM uses or one being prepared). A vm
// start that begins meanwhile waits for it (startJob.imageGC). One runs at
// a time; asked again meanwhile, it runs once more afterwards with the then
// current entries.
func (r *Runtime) gcVMImages() {
	gc, ok := r.vmBackend().(imageCollector)
	if !ok || !r.vmSwept {
		return
	}
	if r.vmGC != nil {
		r.vmGCAgain = true
		return
	}
	var keep []string
	for _, c := range r.ctrs {
		if !c.removed && c.spec.isolation() == IsolationVM && c.spec.Image != "" {
			keep = append(keep, c.spec.Image)
		}
		if n := c.pending; n != nil && n.isolation() == IsolationVM && n.Image != "" {
			keep = append(keep, n.Image)
		}
		if held := r.backendOf(c); held != nil && held.Kind() == IsolationVM && c.runningImage != "" {
			keep = append(keep, c.runningImage)
		}
	}
	for _, h := range r.heldImages {
		if h.Image != "" {
			keep = append(keep, h.Image)
		}
	}
	slices.Sort(keep)
	keep = slices.Compact(keep)
	done := make(chan struct{})
	r.vmGC = done
	r.goDocker(func(ctx context.Context) func() {
		_ = gc.GCImages(ctx, keep) // best effort: the next one retries
		close(done)
		return func() {
			r.vmGC = nil
			if r.vmGCAgain {
				r.vmGCAgain = false
				r.gcVMImages()
			}
		}
	})
}

// policyRequiresVM reports whether the document's isolation policy p allows
// only VMs: vm, and fail-closed any value the agent does not know (a newer
// gateway's stricter policy must never run a container). "" and container
// leave each entry's own isolation.
func policyRequiresVM(p string) bool {
	return p != "" && p != IsolationContainer
}
