// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"errors"
	"io"
	"net/http"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wlrt/docker"
	"op-ai-server-agent/internal/wlrt/vm"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Agent states of a workload container.
const (
	StateStopped      = "stopped"
	StatePulling      = "pulling"
	StateStarting     = "starting"
	StateRunning      = "running"
	StateStopping     = "stopping"
	StateBackoff      = "backoff"
	StateStartFailed  = "start_failed"
	StateCrashed      = "crashed"
	StateNotPermitted = "not_permitted"
)

// Reason codes the runtime reports (besides the policy reasons
// ReasonImageDigestRequired / ReasonImageNotAllowed and the Docker client's
// reason classes).
const (
	ReasonUnsupportedOS   = "unsupported_os"
	ReasonAdmissionWait   = "admission_wait"
	ReasonStartTimeout    = "start_timeout"
	ReasonForceStopped    = "force_stopped"
	ReasonManual          = "manual"
	ReasonIdle            = "idle"
	ReasonExited          = "exited"
	ReasonOOMKilled       = "oom_killed"
	ReasonNoPort          = "no_port"
	ReasonNotPermitted    = "not_permitted"
	ReasonDockerNotUsable = "docker_not_usable"
	ReasonAgentOffline    = "agent_offline"
	// ReasonVMRequired: a container entry where only VMs may run (the local
	// workload_require_vm or the document's isolation policy vm).
	ReasonVMRequired = "vm_required"
	// ReasonVMNotEnabled: a vm entry on a runtime without a vm backend.
	ReasonVMNotEnabled = "vm_not_enabled"
	// ReasonVMNotUsable: an entry with volumes while the vm backend's sweep
	// of what an earlier agent left keeps failing (a leftover VM may still
	// write the volume); it starts once a retry succeeds.
	ReasonVMNotUsable = "vm_not_usable"
	// ReasonRootfsPrepareFailed: a vm entry's image could not be prepared
	// as a VM root filesystem (reported by the vm backend).
	ReasonRootfsPrepareFailed = "rootfs_prepare_failed"
)

// Lifecycle values of the gateway's container definition.
const (
	modeOnDemand     = "on_demand"
	modePinned       = "pinned"
	modeManual       = "manual"
	adminForceRun    = "force_running"
	adminForceStop   = "force_stopped"
	defaultMaxCtrs   = 8
	defaultIdleSecs  = 600
	defaultStartSecs = 120
)

// Timing knobs (vars, so a test could shrink them; the fake clock makes that
// unnecessary for the runtime's own tests).
var (
	backoffBase        = 1 * time.Second
	backoffCap         = 60 * time.Second
	stableRunThreshold = 60 * time.Second
	idleScanInterval   = 15 * time.Second
	stopGrace          = 10 * time.Second
	healthInterval     = 500 * time.Millisecond
	healthProbeTimeout = 2 * time.Second
	// tcpSettle is how long a TCP readiness probe waits for the peer to
	// close a fresh connection (Docker's port proxy does when nothing
	// listens behind it).
	tcpSettle = 250 * time.Millisecond
	// maxPullExtension caps how far time spent pulling extends a waiter's
	// startup_timeout_seconds deadline: the gateway waits for response
	// headers startup_timeout_seconds + 600 s, so an answer always arrives
	// within its budget.
	maxPullExtension = 540 * time.Second
	// monitorInterval is how often running containers are inspected for an
	// exit (the client has no events/wait API).
	monitorInterval = 5 * time.Second
	// admitRecheckInterval re-evaluates admission_wait containers: live
	// available memory changes without any runtime event.
	admitRecheckInterval = 1 * time.Second
	// adoptRetryInterval retries the startup adoption sweep after a Docker
	// failure.
	adoptRetryInterval = 5 * time.Second
	// adoptAttemptTimeout bounds how long one Docker adoption attempt may
	// hold the vm entries with volumes undecided: past it they read
	// docker_not_usable (adoptTimedOut) until it ends. Container entries
	// keep waiting for the adoption, whatever it takes.
	adoptAttemptTimeout = 2 * time.Minute
	// statsInterval is how often running containers' CPU and memory and the
	// host's busy CPU time are read (cpu.go).
	statsInterval = 10 * time.Second
	// vmCloseTimeout bounds the vm backend's stop of every instance at
	// Close: one stop with the grace (they run in parallel) plus slack.
	vmCloseTimeout = vm.MaxStopDuration(stopGrace) + 5*time.Second
)

// ErrNotFound: the id is not a container of the applied document.
var ErrNotFound = errors.New("workload container not found")

// ErrStartTimeout: the container did not become ready within its startup
// timeout (or its start attempt failed).
var ErrStartTimeout = errors.New("workload container did not become ready in time")

// ErrUnavailable: the container cannot serve now; Reason is one of
// force_stopped, not_permitted, no_port, docker_not_usable, agent_offline.
type ErrUnavailable struct{ Reason string }

func (e ErrUnavailable) Error() string { return "workload container unavailable: " + e.Reason }

// dockerAPI is the Docker Engine surface the runtime uses (*docker.Client).
type dockerAPI interface {
	Pull(ctx context.Context, image, registryAuth string) error
	CreateNetwork(ctx context.Context, name string, labels map[string]string) (string, error)
	RemoveNetwork(ctx context.Context, id string) error
	Create(ctx context.Context, name string, cfg docker.CreateConfig) (string, error)
	Start(ctx context.Context, id string) error
	Stop(ctx context.Context, id string, grace time.Duration) error
	Kill(ctx context.Context, id string) error
	Remove(ctx context.Context, id string) error
	Inspect(ctx context.Context, id string) (docker.ContainerInfo, error)
	ListLabelled(ctx context.Context, label string) ([]docker.ContainerSummary, error)
	Logs(ctx context.Context, id string, since time.Time, stdout bool) (io.ReadCloser, error)
	Attach(ctx context.Context, id string) (*docker.AttachedStream, error)
	AttachStderr(ctx context.Context, id string) (io.ReadCloser, error)
	Restart(ctx context.Context, id string, grace time.Duration) error
	Stats(ctx context.Context, id string) (docker.Stats, error)
	RemoveImage(ctx context.Context, ref string) error
	Pause(ctx context.Context, id string) error
	Unpause(ctx context.Context, id string) error
	Exec(ctx context.Context, id string, cmd []string) (string, int, error)
	ExecRunning(ctx context.Context, execID string) (bool, error)
}

// timer and clock let a test drive every runtime timer.
type timer interface{ Stop() bool }

type clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) timer
}

type realClock struct{ now func() time.Time }

func (c realClock) Now() time.Time { return c.now() }

func (realClock) AfterFunc(d time.Duration, f func()) timer { return time.AfterFunc(d, f) }

// Options configures a Runtime.
type Options struct {
	// Docker is the Engine client; nil = Docker not usable (always nil on
	// Windows, where every container is not_permitted/unsupported_os).
	Docker             dockerAPI
	AllowedImages      []string
	AllowGatewayImages bool
	// MaxContainers caps the containers holding a Docker container; 0 = 8.
	MaxContainers int
	// MemoryReserveMB is kept free of container memory limits.
	MemoryReserveMB int
	// AvailableMemoryMB returns live available host RAM. 0 = no reading
	// (none yet, or unavailable on this host): the memory check is skipped
	// and only MaxContainers applies. nil disables the memory check too.
	AvailableMemoryMB func() int
	GOOS              string
	Now               func() time.Time

	// HostCPUBusy reads the host's cumulative busy CPU time in nanoseconds
	// (0 = no reading). nil = the gopsutil reading (cpu.go).
	HostCPUBusy func(ctx context.Context) uint64

	// AreasDir is workload_areas_dir, where agent instances' area working
	// copies live (areas.go); "" = instances get no areas and the areas
	// header is ignored. AreaGrace is how long a stopped instance's copies
	// stay (workload_area_grace_seconds).
	AreasDir  string
	AreaGrace time.Duration
	// NoVolumes refuses every definition with volumes (volumes_unsupported):
	// the process may not read and own the containers' files
	// (VolumeCapable is false).
	NoVolumes bool
	// GatewayURL and GatewayClient reach the gateway's area relay: an area's
	// relay path is joined to GatewayURL and called with GatewayClient (the
	// agent's own gateway transport). A nil client = no relay.
	GatewayURL    string
	GatewayClient *http.Client

	// VM is the backend vm entries run on; nil = none (vm entries are
	// not_permitted/vm_not_enabled). RequireVM is workload_require_vm: a
	// container entry is not_permitted/vm_required. VMOverheadMB is
	// workload_vm_overhead_mb, the host memory a VM needs beyond its
	// entry's memory_mb.
	VM           backend
	RequireVM    bool
	VMOverheadMB int
	// Images is the image store of storage-delivered images; nil = none (a
	// container entry on op-images.invalid reads image_not_delivered, and
	// ImageStatus is nil).
	Images ImageStore

	clock       clock                                             // tests only; default: real timers on Now
	healthCheck func(ctx context.Context, addr, path string) bool // tests only; default: healthCheckVia over the runtime's dial
	// areaMounts (tests only) replaces the mounts of an instance's areas
	// before the mount policy checks them.
	areaMounts func(mounts []docker.Mount) []docker.Mount
}

// Runtime runs the workload document's containers. One owner goroutine holds
// all state and makes every decision; Docker calls, health probes and timers
// run elsewhere and post closures back to it.
type Runtime struct {
	o      Options
	clk    clock
	health func(ctx context.Context, addr, path string) bool
	// dockerBE is o.Docker as a backend (nil when o.Docker is nil);
	// transport reaches the instances (Transport).
	dockerBE  backend
	transport *http.Transport

	cmds        chan func()
	done        chan struct{}
	transitions chan struct{}
	closeOnce   sync.Once
	wg          sync.WaitGroup
	ctx         context.Context
	cancelCtx   context.CancelFunc

	statusMu sync.Mutex
	status   []sample.WorkloadContainerStatus
	// imgKeep and imgNames are the snapshot ImageStatus reads
	// (publishImages), under statusMu.
	imgKeep, imgNames []string

	// logs holds every container's retained and live output (logs.go);
	// hostBusy is the last host busy-CPU reading (cpu.go).
	logs     *logHub
	hostBusy atomic.Uint64

	// areas is what the runtime knows about area working copies off the
	// owner (areas.go); chownWarned: sync.chown_failed was logged.
	areas       areaRegistry
	chownWarned atomic.Bool

	// The router (listener.go): token is the applied document's bearer secret.
	token        atomic.Pointer[string]
	routerMu     sync.Mutex
	router       *routerListener
	routerClosed bool
	upgraded     connSet // hijacked router connections
	// routerHandler replaces the router handler in tests.
	routerHandler http.Handler
	// The router's wanted binding and its bind retry (listener.go); guarded
	// by routerMu.
	routerWant     routerWant
	routerRetry    *time.Timer
	routerRetryGen uint64
	routerBackoff  time.Duration
	routerWarnedAt time.Time
	routerRetryMin time.Duration
	routerRetryMax time.Duration

	// Owner-only state below.
	ctrs   map[string]*ctr
	timers map[*tref]struct{}
	// pulled are the images this runtime pulled, per backend kind;
	// imageRemovals are the image removals in flight, each closed when
	// done (a start of that image on that backend waits for it).
	pulled        map[pulledKey]bool
	imageRemovals map[pulledKey]chan struct{}
	// vmGC is the vm backend's image collection in flight (closed when it
	// is done), nil while none runs; vmGCAgain: another one was asked for
	// meanwhile (gcVMImages).
	vmGC      chan struct{}
	vmGCAgain bool
	// storeGC: the image store's collection is in flight; storeGCAgain:
	// another one was asked for meanwhile (collectImages).
	storeGC      bool
	storeGCAgain bool
	applied      bool
	// adopt is the Docker backend's startup phase (adopt or remove what an
	// earlier agent left), vmAdopt the vm backend's (sweep): each gates only
	// the starts on its own backend.
	adopt     adoptPhase
	vmAdopt   adoptPhase
	dockerErr string // reason of the last failed Docker adoption sweep, "" when fine
	adoptT    *tref
	// adoptAttemptT bounds the Docker adoption attempt in flight
	// (adoptAttemptTimeout); adoptTimedOut: it outlived the bound and has
	// not ended. vmSwept: a vm sweep succeeded; vmSweepT retries a failed
	// one, vmSweepWarned: its failure was logged.
	adoptAttemptT *tref
	adoptTimedOut bool
	vmSwept       bool
	vmSweepT      *tref
	vmSweepWarned bool
	// stuckStale are the stale containers with volumes the Docker adoption
	// could neither stop nor kill; stuckT retries them (stuckDone).
	stuckStale []docker.ContainerSummary
	stuckT     *tref
	// stuckWarned are the stuck containers already logged at warn level;
	// later retries log them at debug level.
	stuckWarned map[string]bool
	// foreignSweeps are the sweeps in flight of a leftover on a backend its
	// entry no longer runs on, by entry id (startJob.foreignSweep).
	foreignSweeps map[string]chan struct{}
	idleT         *tref
	monitorT      *tref
	statsT        *tref
	retainT       *tref // the age cap of retained volumes (sweepRetained)
	admitT        *tref
	stopped       bool

	// isolationPolicy is the applied document's IsolationPolicy.
	isolationPolicy string
	// heldImages and imageNames are the applied document's HeldImages and
	// ImageNames (imageKeep, ImageStatus).
	heldImages []HeldImage
	imageNames []string
	// areaDirs are the instance directories below AreasDir in their grace
	// period or being deleted (areas.go).
	areaDirs map[string]*areaDir
	// closingSince is when a container left the document with areas still open.
	closingSince map[string]time.Time
}

type adoptPhase int

const (
	adoptNone adoptPhase = iota
	adoptRunning
	adoptDone
)

// New starts the runtime's owner goroutine. It does nothing to Docker before
// the first Apply.
func New(o Options) *Runtime {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.MaxContainers <= 0 {
		o.MaxContainers = defaultMaxCtrs
	}
	if o.GOOS == "windows" {
		// Docker bind mounts take a POSIX source path: no area working
		// copies on Windows (the agent does not declare area_sync there).
		o.AreasDir = ""
	}
	clk := o.clock
	if clk == nil {
		clk = realClock{now: o.Now}
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runtime{
		o: o, clk: clk, health: o.healthCheck,
		cmds:        make(chan func()),
		done:        make(chan struct{}),
		transitions: make(chan struct{}, 1),
		ctx:         ctx, cancelCtx: cancel,
		ctrs:   map[string]*ctr{},
		timers: map[*tref]struct{}{},
		pulled: map[pulledKey]bool{},
		logs:   newLogHub(o.Now),

		imageRemovals: map[pulledKey]chan struct{}{},
		foreignSweeps: map[string]chan struct{}{},

		areaDirs:     map[string]*areaDir{},
		closingSince: map[string]time.Time{},

		routerRetryMin: routerRetryMinDelay,
		routerRetryMax: routerRetryMaxDelay,
	}
	if o.Docker != nil {
		r.dockerBE = dockerBackend{o.Docker}
	}
	r.transport = newInstanceTransport(r.dial)
	if r.health == nil {
		r.health = func(ctx context.Context, addr, path string) bool { return healthCheckVia(ctx, r.dial, addr, path) }
	}
	go r.run()
	if left := leftoverAreaDirs(o.AreasDir); len(left) > 0 {
		// A previous agent process left these; their instances were removed
		// with it, so they get the grace period like any stopped instance's.
		r.post(func() {
			for _, iid := range left {
				r.scheduleAreaDelete(iid)
			}
		})
	}
	return r
}

func (r *Runtime) run() {
	defer close(r.done)
	for !r.stopped {
		f := <-r.cmds
		f()
		r.publish()
	}
}

// post hands f to the owner, or drops it once the owner has stopped.
func (r *Runtime) post(f func()) {
	select {
	case r.cmds <- f:
	case <-r.done:
	}
}

// call runs f on the owner and waits for it (false once closed). The status
// snapshot is published before the ack, so a caller that reads Status right
// after (Apply, then Status) sees what f did; run's own publish after it then
// finds nothing changed.
func (r *Runtime) call(f func()) bool {
	ack := make(chan struct{})
	r.post(func() { f(); r.publish(); close(ack) })
	select {
	case <-ack:
		return true
	case <-r.done:
		return false
	}
}

// tref is a cancellable owner timer: its closure runs on the owner only while
// live, so a cancel that loses the race with the firing still wins.
type tref struct {
	t    timer
	live bool
}

// after runs f on the owner after d unless cancelled first.
func (r *Runtime) after(d time.Duration, f func()) *tref {
	tr := &tref{live: true}
	r.timers[tr] = struct{}{}
	r.wg.Add(1)
	tr.t = r.clk.AfterFunc(d, func() {
		defer r.wg.Done()
		r.post(func() {
			if !tr.live {
				return
			}
			tr.live = false
			delete(r.timers, tr)
			f()
		})
	})
	return tr
}

// cancel stops *p (nil-safe) and clears it.
func (r *Runtime) cancel(p **tref) {
	tr := *p
	if tr == nil {
		return
	}
	*p = nil
	tr.live = false
	delete(r.timers, tr)
	if tr.t.Stop() {
		r.wg.Done()
	}
}

// goDocker runs work off the owner; the closure it returns runs on the owner.
func (r *Runtime) goDocker(work func(ctx context.Context) func()) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.post(work(r.ctx))
	}()
}

// Apply reconciles the containers to doc. The first Apply also adopts or
// removes the labelled containers a previous agent left behind.
func (r *Runtime) Apply(doc Document) {
	tok := doc.RouterToken
	if old := r.token.Swap(&tok); old != nil && *old != tok {
		r.upgraded.closeAll() // a rotated token ends the sessions it opened
	}
	r.call(func() { r.apply(doc) })
}

type ensureResult struct {
	addr    string
	release func()
	err     error
}

// waiter is one blocked Ensure. Its own deadline is startup_timeout_seconds
// from the Ensure call, extended by the container's pulling time since then
// (at most maxPullExtension); t fires it.
type waiter struct {
	reply chan ensureResult
	start time.Time
	pull0 time.Duration
	t     *tref
}

func noop() { /* nothing to release */ }

// Ensure returns the loopback address of container id once it is running,
// starting it when needed. It blocks until ready, a startup timeout
// (ErrStartTimeout), a refusal (ErrUnavailable) or ctx ends. On success the
// caller must call release; until then the container is pinned against the
// idle stop.
func (r *Runtime) Ensure(ctx context.Context, id string) (string, func(), error) {
	return r.await(ctx, id, func(w *waiter) { r.ensure(id, w) })
}

// await runs start (on the owner) for a new waiter on container id and waits
// for its answer, as Ensure documents.
func (r *Runtime) await(ctx context.Context, id string, start func(w *waiter)) (string, func(), error) {
	w := &waiter{reply: make(chan ensureResult, 1)}
	r.post(func() { start(w) })
	select {
	case res := <-w.reply:
		return res.addr, res.release, res.err
	case <-ctx.Done():
		r.call(func() { r.dropWaiter(id, w) })
		select {
		case res := <-w.reply:
			if res.err == nil {
				res.release()
			}
		default:
		}
		return "", noop, ctx.Err()
	case <-r.done:
		select {
		case res := <-w.reply:
			return res.addr, res.release, res.err
		default:
		}
		return "", noop, ErrUnavailable{Reason: ReasonAgentOffline}
	}
}

// Open pins container id for the idle scan (an open WebSocket or stream)
// until the returned release is called. Unknown ids get a no-op pin.
func (r *Runtime) Open(id string) func() {
	var rel func()
	if !r.call(func() {
		if c := r.ctrs[id]; c != nil && !c.removed {
			rel = r.pin(c)
		}
	}) || rel == nil {
		return noop
	}
	return rel
}

// pin counts one user of c and returns its idempotent release.
func (r *Runtime) pin(c *ctr) func() {
	c.pins++
	c.lastUsed = r.clk.Now()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.post(func() {
				if c.pins > 0 {
					c.pins--
				}
				c.lastUsed = r.clk.Now()
				r.settleWhenQuiet(c)
			})
		})
	}
}

// Status returns one entry per container of the applied document.
func (r *Runtime) Status() []sample.WorkloadContainerStatus {
	r.statusMu.Lock()
	defer r.statusMu.Unlock()
	out := make([]sample.WorkloadContainerStatus, len(r.status))
	copy(out, r.status)
	for i := range out {
		if out[i].ExitCode != nil {
			v := *out[i].ExitCode
			out[i].ExitCode = &v
		}
	}
	return out
}

// Transitions signals (coalesced, buffered 1) whenever Status changed.
func (r *Runtime) Transitions() <-chan struct{} { return r.transitions }

// Close stops the owner, cancels in-flight Docker calls and waits for every
// side goroutine. Containers keep running: the next agent adopts them --
// except those of instances with area working copies, which are stopped so
// the copies can make their final push (closeAllAreas); the next agent
// removes every instance at adoption anyway. VMs cannot be adopted: after
// the final pushes the vm backend stops every instance (closer), bounded by
// vmCloseTimeout.
func (r *Runtime) Close() {
	r.stopRouter()
	r.closeOnce.Do(func() {
		r.post(r.handleClose)
	})
	<-r.done
	r.wg.Wait()
	r.closeAllAreas()
	if c, ok := r.vmBackend().(closer); ok {
		ctx, cancel := context.WithTimeout(context.Background(), vmCloseTimeout)
		c.CloseAll(ctx)
		cancel()
	}
	r.transport.CloseIdleConnections()
}

func (r *Runtime) handleClose() {
	r.cancelCtx()
	for tr := range r.timers {
		t := tr
		r.cancel(&t)
	}
	r.adoptT, r.idleT, r.monitorT, r.statsT, r.admitT, r.retainT = nil, nil, nil, nil, nil, nil
	r.adoptAttemptT, r.vmSweepT, r.stuckT = nil, nil, nil
	for _, id := range r.sortedIDs() {
		c := r.ctrs[id]
		c.startupT, c.healthT, c.stableT, c.backoffT, c.sweepT = nil, nil, nil, nil, nil
		r.failWaiters(c, ErrUnavailable{Reason: ReasonAgentOffline})
		if c.areaSet != nil {
			// closeAllAreas stops this container before the copies push.
			c.areaSet.setContainer(r.backendOf(c), c.dockerID)
		}
	}
	r.stopped = true
}

func (r *Runtime) sortedIDs() []string {
	ids := make([]string, 0, len(r.ctrs))
	for id := range r.ctrs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// apply merges doc into the container table.
func (r *Runtime) apply(doc Document) {
	now := r.clk.Now()
	r.isolationPolicy = doc.IsolationPolicy
	r.heldImages, r.imageNames = slices.Clone(doc.HeldImages), slices.Clone(doc.ImageNames)
	seen := make(map[string]bool, len(doc.Containers))
	for _, s := range doc.Containers {
		if s.ID == "" || seen[s.ID] || instanceNameRe.MatchString(s.ID) {
			continue // ids shaped like an instance name are reserved
		}
		seen[s.ID] = true
		s.normalizeAgent()
		if len(s.Volumes) > 0 && !s.PerUser {
			r.keepAreaDir(s.ID) // its volumes' working copies are still wanted
		}
		c := r.ctrs[s.ID]
		switch {
		case c == nil:
			c = &ctr{id: s.ID, state: StateStopped, since: now}
			r.ctrs[s.ID] = c
		case c.spec.SpecHash == s.SpecHash:
			c.pending = nil // back at the spec it runs: nothing waits
		case s.Apply == ApplyWhenIdle && c.upOrComingUp():
			// The new spec waits for c's first quiet moment
			// (switchWhenQuiet); a newer document replaces it.
			next := s
			c.pending = &next
			s = heldSpec(c.spec, next)
		default:
			c.pending = nil
			r.respec(c)
		}
		c.removed = false
		c.spec = s
		r.logs.configure(s.ID, s.Secrets, s.RegistryAuth)
	}
	for id, c := range r.ctrs {
		if c.parent != "" {
			continue // instances follow their definition (dropStaleInstances)
		}
		if !seen[id] {
			c.removed, c.pending = true, nil
			// Answer now, not after the stop: the id is gone.
			r.failWaiters(c, ErrNotFound)
		}
	}
	r.dropStaleInstances()
	if !r.applied {
		r.applied = true
		r.armPeriodic()
	}
	r.sweepRetained()
	r.beginAdoption()
	r.reconcileAll()
	r.collectImages()
}

// respec prepares c for a new spec: a fresh failure streak (an old backoff
// no longer applies), and a container that is up or coming up under the old
// one restarts.
func (r *Runtime) respec(c *ctr) {
	c.failures = 0
	r.cancel(&c.backoffT)
	switch c.state {
	case StateBackoff, StateStartFailed, StateCrashed:
		r.setState(c, StateStopped, "")
	case StatePulling, StateStarting, StateRunning:
		c.restart = !c.admitWait
	}
}

// upOrComingUp: c runs, starts or pulls under its spec. A start still
// waiting for admission (admitWait) has no container yet: not up.
func (c *ctr) upOrComingUp() bool {
	switch c.state {
	case StatePulling, StateRunning:
		return true
	case StateStarting:
		return !c.admitWait
	}
	return false
}

// holdsOldSpec: c is up or coming up under its spec and not quiet (a call,
// pin or waiter uses it, or its start is in flight) -- what keeps a new
// spec waiting under ApplyWhenIdle. A container that is down (stopped,
// stopping, backing off, failed) holds nothing: its waiters only want a
// container, and the new spec serves them.
func (c *ctr) holdsOldSpec() bool {
	return c.upOrComingUp() && !c.quiet()
}

// heldSpec is the spec a container keeps while next waits for its quiet
// moment (ApplyWhenIdle): running, what its container was built from --
// the hashed fields, the secrets and registry credential its log masking
// needs, and the health path its image answers -- with next's settings
// that never recreate a container (mode, admin state, timeouts, names, the
// live volume areas, apply), which act at once.
func heldSpec(running, next ContainerSpec) ContainerSpec {
	held := running
	held.Slug, held.Name = next.Slug, next.Name
	held.Mode, held.AdminState = next.Mode, next.AdminState
	held.IdleTimeoutSeconds, held.StartupTimeoutSeconds = next.IdleTimeoutSeconds, next.StartupTimeoutSeconds
	held.VolumeAreaIDs, held.Apply = next.VolumeAreaIDs, next.Apply
	return held
}

// quiet: no call, pin or waiter on c and no pipeline in flight.
func (c *ctr) quiet() bool { return !c.busy && c.pins == 0 && len(c.waiters) == 0 }

// switchWhenQuiet applies what waits for c's first quiet moment
// (ApplyWhenIdle), or for c going down, and reports whether it did: c takes
// its pending spec (respec: a container up under the old one restarts,
// once), or, as an instance still on the old spec of its definition, it is
// removed and its waiters retry on a new instance of the new one. The caller
// reconciles c.
func (r *Runtime) switchWhenQuiet(c *ctr) bool {
	if c.removed || c.busy || c.holdsOldSpec() {
		return false // (a stop in flight: its end reconciles c)
	}
	if s := c.pending; s != nil {
		c.pending = nil
		r.respec(c)
		c.spec = *s
		r.logs.configure(s.ID, s.Secrets, s.RegistryAuth)
		return true
	}
	if r.staleInstance(c) {
		c.removed = true
		r.failWaiters(c, ErrUnavailable{Reason: ReasonInstanceStopping})
		return true
	}
	return false
}

// settleWhenQuiet is switchWhenQuiet where no reconcile follows anyway (a
// pin release, a container that came up, the idle scan): it reconciles c
// when it switched.
func (r *Runtime) settleWhenQuiet(c *ctr) bool {
	if !r.switchWhenQuiet(c) {
		return false
	}
	r.reconcile(c)
	return true
}

func (r *Runtime) dockerUsable() bool { return r.o.Docker != nil && r.o.GOOS != "windows" }

// dockerFailed: the Docker adoption attempt failed and c runs on Docker,
// or c has volumes, which a stale container on Docker may still write
// (adoptedFor). An attempt that outlived adoptAttemptTimeout
// (adoptTimedOut) and a stale container with volumes that could not be
// stopped (stuckStale) hold only the vm entries with volumes: a container
// entry waits for its own adoption, and its own start sweeps its id. A vm
// entry without volumes never waits for Docker.
func (r *Runtime) dockerFailed(c *ctr) bool {
	vm := c.spec.isolation() == IsolationVM
	if r.dockerErr != "" {
		return !vm || r.hasVolumes(c)
	}
	return (len(r.stuckStale) > 0 || r.adoptTimedOut) && vm && r.hasVolumes(c)
}

// vmFailed: a vm sweep of what an earlier agent left failed and no retry
// has succeeded yet, and c has volumes, which a leftover VM may still write
// (adoptedFor). Entries without volumes never wait for the vm sweep.
func (r *Runtime) vmFailed(c *ctr) bool {
	return r.vmBackend() != nil && r.vmAdopt == adoptDone && !r.vmSwept && r.hasVolumes(c)
}

// hasVolumes: c mounts volumes -- a definition's from the document, a
// per-user instance's from its request -- or is an instance of a
// definition with volumes.
func (r *Runtime) hasVolumes(c *ctr) bool {
	if len(c.spec.Volumes) > 0 || slices.ContainsFunc(c.areaSpecs, func(a InstanceArea) bool { return a.Kind == AreaKindVolume }) {
		return true
	}
	p := r.ctrs[c.parent]
	return c.parent != "" && p != nil && len(p.spec.Volumes) > 0
}

// dockerSettled: the Docker adoption succeeded, or there is no usable
// Docker at all. A failed or timed-out attempt is not settled.
func (r *Runtime) dockerSettled() bool { return !r.dockerUsable() || r.adopt == adoptDone }

// vmSettled: a vm sweep succeeded, or there is no vm backend.
func (r *Runtime) vmSettled() bool { return r.vmBackend() == nil || r.vmSwept }

func (r *Runtime) reconcileAll() {
	for _, id := range r.sortedIDs() {
		if c := r.ctrs[id]; c != nil {
			r.reconcile(c)
		}
	}
}

// armPeriodic starts the idle scan and the exit monitor (after the first
// Apply: before it the runtime does nothing).
func (r *Runtime) armPeriodic() {
	var idle, mon, stats func()
	idle = func() {
		r.idleT = r.after(idleScanInterval, idle)
		r.scanIdle()
	}
	mon = func() {
		r.monitorT = r.after(monitorInterval, mon)
		r.monitor()
	}
	stats = func() {
		r.statsT = r.after(statsInterval, stats)
		r.pollStats()
	}
	var retain func()
	retain = func() {
		r.retainT = r.after(retainSweepInterval, retain)
		r.sweepRetained()
	}
	if r.o.AreasDir != "" {
		r.retainT = r.after(retainSweepInterval, retain)
	}
	r.statsT = r.after(statsInterval, stats)
	r.idleT = r.after(idleScanInterval, idle)
	r.monitorT = r.after(monitorInterval, mon)
}

// ensure is Ensure on the owner.
func (r *Runtime) ensure(id string, w *waiter) {
	c := r.ctrs[id]
	if c == nil || c.removed || c.spec.PerUser {
		// A per_user definition is reached only through its instances.
		w.reply <- ensureResult{release: noop, err: ErrNotFound}
		return
	}
	if b := r.block(c); b != nil {
		w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: b.unavailable}}
		return
	}
	stdio := isStdio(c.spec)
	if !stdio && (c.spec.Port == nil || *c.spec.Port <= 0) {
		// A stdio container serves no port: the router relays its stdio.
		w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: ReasonNoPort}}
		return
	}
	if r.dockerFailed(c) {
		w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: ReasonDockerNotUsable}}
		return
	}
	if r.vmFailed(c) {
		w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: ReasonVMNotUsable}}
		return
	}
	if c.state == StateBackoff && c.reason == ReasonImageNotDelivered {
		if !r.imageDelivered(c) {
			// Known to fail until a copy delivers the image: answer now
			// rather than after the backoff or the startup timeout.
			w.reply <- ensureResult{release: noop, err: ErrUnavailable{Reason: ReasonImageNotDelivered}}
			return
		}
		r.cancel(&c.backoffT) // delivered meanwhile: start now
	}
	if c.state == StateRunning && (c.hostPort > 0 || stdio) && !c.busy {
		w.reply <- ensureResult{addr: r.addrOf(c), release: r.pin(c)}
		return
	}
	now := r.clk.Now()
	w.start, w.pull0 = now, c.pullTotal(now)
	c.waiters = append(c.waiters, w)
	r.armWaiter(c, w)
	r.reconcile(c)
}

// waiterDue is w's deadline at now and the pull extension it includes.
func (r *Runtime) waiterDue(c *ctr, w *waiter, now time.Time) (time.Time, time.Duration) {
	ext := min(c.pullTotal(now)-w.pull0, maxPullExtension)
	return w.start.Add(c.startupTimeout() + ext), ext
}

// armWaiter (re)times w's deadline timer. While c pulls the deadline moves
// with the clock, so the timer is set for when the extension would hit its
// cap; leaving pulling re-times it exactly (setState).
func (r *Runtime) armWaiter(c *ctr, w *waiter) {
	r.cancel(&w.t)
	now := r.clk.Now()
	due, ext := r.waiterDue(c, w, now)
	d := due.Sub(now)
	if c.state == StatePulling {
		d += maxPullExtension - ext
	}
	w.t = r.after(max(d, 0), func() { w.t = nil; r.checkWaiter(c, w) })
}

// checkWaiter answers ErrStartTimeout once w's deadline has passed; the
// container keeps its own lifecycle.
func (r *Runtime) checkWaiter(c *ctr, w *waiter) {
	now := r.clk.Now()
	due, ext := r.waiterDue(c, w, now)
	if (c.state == StatePulling && ext < maxPullExtension) || now.Before(due) {
		r.armWaiter(c, w)
		return
	}
	for i, x := range c.waiters {
		if x == w {
			c.waiters = append(c.waiters[:i], c.waiters[i+1:]...)
			w.reply <- ensureResult{release: noop, err: ErrStartTimeout}
			break
		}
	}
	if c.admitWait && !now.Before(c.admitDue) {
		// The admission wait is up at the same moment: it ends as
		// start_failed/admission_wait, not as a plain stop for want of a
		// waiter.
		r.cancel(&c.startupT)
		r.admissionTimedOut(c)
	}
	r.reconcile(c)
}

func (r *Runtime) dropWaiter(id string, w *waiter) {
	c := r.ctrs[id]
	if c == nil {
		return
	}
	for i, x := range c.waiters {
		if x == w {
			r.cancel(&w.t)
			c.waiters = append(c.waiters[:i], c.waiters[i+1:]...)
			break
		}
	}
	r.reconcile(c)
}

// failWaiters answers every waiter of c with err.
func (r *Runtime) failWaiters(c *ctr, err error) {
	for _, w := range c.waiters {
		r.cancel(&w.t)
		w.reply <- ensureResult{release: noop, err: err}
	}
	c.waiters = nil
}

// serveWaiters answers every waiter of a running c with its address.
func (r *Runtime) serveWaiters(c *ctr) {
	for _, w := range c.waiters {
		r.cancel(&w.t)
		w.reply <- ensureResult{addr: r.addrOf(c), release: r.pin(c)}
	}
	c.waiters = nil
}

func isDockerUnusable(reason string) bool {
	return reason == docker.ReasonUnreachable || reason == docker.ReasonNoAccess || reason == docker.ReasonAPIVersionUnsupported
}

// startErr is what a waiter gets when a start attempt fails with reason.
func startErr(reason string) error {
	switch {
	case isDockerUnusable(reason):
		return ErrUnavailable{Reason: ReasonDockerNotUsable}
	case reason == ReasonAreaLeased:
		// Not a timeout: the gateway tells the session why it cannot start.
		return ErrUnavailable{Reason: ReasonAreaLeased}
	case reason == ReasonImageNotDelivered:
		// Neither: the image has to be copied here first.
		return ErrUnavailable{Reason: ReasonImageNotDelivered}
	}
	return ErrStartTimeout
}
