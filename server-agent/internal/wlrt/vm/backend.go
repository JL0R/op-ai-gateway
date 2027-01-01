// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"errors"
	"log/slog"
	"op-ai-server-agent/internal/ocipull"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// The stop bounds after the grace: the guest's reply slack, QMP quit and
// the helpers' SIGTERM before SIGKILL.
const stopReplySlack, quitTimeout, helperStopTimeout = 2 * time.Second, 5 * time.Second, 2 * time.Second

// startTimeout bounds one boot attempt: the helpers' sockets, the guest's
// hello and its started reply.
const startTimeout = 30 * time.Second

// agentStopGrace is the workload grace of a stop the agent itself makes
// (CloseAll, the graceful sweep): wlrt's stopGrace.
const agentStopGrace = 10 * time.Second

// MaxStopDuration bounds one Stop with grace: grace + stopReplySlack +
// quitTimeout + helperStopTimeout (19 s at 10 s).
func MaxStopDuration(grace time.Duration) time.Duration {
	return grace + stopReplySlack + quitTimeout + helperStopTimeout
}

// Info.State values.
const (
	stateCreated = "created"
	stateRunning = "running"
	stateExited  = "exited"
)

// Options configure a Backend.
type Options struct {
	// Dir is workload_vm_dir: rootfs, blobs, run and sock live below it.
	Dir string
	// Host returns the host binaries and guest artifacts, or a stable
	// reason they are unusable.
	Host func(ctx context.Context) (Tools, string)
	// Puller is required unless Source is set; New then builds the rootfs
	// cache and Source = the disk source over the OCI source on Puller and
	// that cache.
	Puller *ocipull.Puller
	// Source resolves images (tests); nil → the disk source above.
	Source ImageSource
	// LocalImages gives the disk source the storage-delivered images (the
	// image store); nil → none is delivered, and such a ref still never
	// reaches the Puller.
	LocalImages            LocalImages
	ScratchMB, RootfsMaxMB int
	AgentVersion           string

	// Test seams; nil → real.
	launcher Launcher
	dial     VsockDialer
	clock    clock
	procStat func(pid int) (cpuNanos, rssBytes uint64, err error)
	cmdline  func(pid int) (string, error)
	signal   func(pid int, sig os.Signal) error
}

// Mount is one host directory shared into the guest over virtiofs.
type Mount struct {
	Source, Target string
	ReadOnly       bool
}

// InstanceSpec is what Create needs for one instance VM.
type InstanceSpec struct {
	RuntimeID, Image, SpecHash string
	Args, Env                  []string
	MemoryMB, VCPUs, Port      int
	Stdio                      bool
	Mounts                     []Mount
	Labels                     map[string]string
}

// Info is the observed state of one instance.
type Info struct {
	ID, State             string
	Running               bool
	ExitCode              int
	StartedAt, FinishedAt time.Time
	Port                  int
	ImageDigest, User     string
	Labels                map[string]string
}

// Backend runs workload instances in VMs: one qemu with its passt and
// virtiofsd helpers per instance, a guest reached over vsock.
type Backend struct {
	dir          string
	host         func(ctx context.Context) (Tools, string)
	src          ImageSource
	cache        *rootfsCache
	cids         *cidAlloc
	launch       Launcher
	dial         VsockDialer
	clk          clock
	procStat     func(pid int) (cpuNanos, rssBytes uint64, err error)
	cmdline      func(pid int) (string, error)
	signalPid    func(pid int, sig os.Signal) error
	scratchMB    int
	agentVersion string
	// warn logs a warning (slog.Warn; tests record it).
	warn func(msg string, args ...any)

	// imgMu orders Create's rootfs lookup and registration against
	// RemoveImage's in-use check and removal.
	imgMu sync.RWMutex

	// runs are the run dirs being created (shared with cache): Sweep
	// leaves them alone.
	runs *runDirs

	mu        sync.Mutex
	instances map[string]*instance
	// execs are the execs whose end is not known yet, by exec id (io.go).
	execs map[string]*execEntry
}

// New returns a Backend. Puller and Source both nil is an error.
func New(o Options) (*Backend, error) {
	if o.Puller == nil && o.Source == nil {
		return nil, errors.New("vm: Options need a Puller or a Source")
	}
	if o.Dir == "" || o.Host == nil {
		return nil, errors.New("vm: Options need Dir and Host")
	}
	b := &Backend{
		dir: o.Dir, host: o.Host, src: o.Source, cids: &cidAlloc{},
		launch: o.launcher, dial: o.dial, clk: o.clock, procStat: o.procStat,
		cmdline: o.cmdline, signalPid: o.signal,
		scratchMB: o.ScratchMB, agentVersion: o.AgentVersion,
		instances: map[string]*instance{}, execs: map[string]*execEntry{},
		warn: slog.Warn,
	}
	if b.launch == nil {
		b.launch = NewLauncher()
	}
	if b.dial == nil {
		b.dial = DialVsock
	}
	if b.clk == nil {
		b.clk = realClock{}
	}
	if b.procStat == nil {
		b.procStat = readProcStat
	}
	if b.cmdline == nil {
		b.cmdline = readCmdline
	}
	if b.signalPid == nil {
		b.signalPid = signalPid
	}
	b.cache = newRootfsCache(o.Dir, o.RootfsMaxMB, rootfsDeps{
		puller: o.Puller, launch: b.launch, dial: b.dial, cids: b.cids, tools: o.Host, clk: b.clk,
	})
	b.runs = b.cache.runs
	if b.src == nil {
		b.src = newDiskSource(newOCISource(o.Puller, b.cache), o.LocalImages)
	}
	return b, nil
}

// Usable is "" when instances can run, else a stable kind reason.
func (b *Backend) Usable() string {
	_, reason := b.host(context.Background())
	return reason
}

// Prepare resolves image (pull, or the image store's layout for a
// storage-delivered image, and rootfs preparation). Every error is an
// *Error.
func (b *Backend) Prepare(ctx context.Context, image, auth string) error {
	_, err := b.src.Resolve(ctx, image, auth)
	return err
}

func notFound() error { return &Error{Reason: ReasonNotFound} }

func newInstanceID() (string, error) { return randomID("vm-") }

// Create records a new instance of s: its rootfs must be prepared
// (Error{not_found} otherwise). It reserves the instance's CID, held until
// Remove, and writes its instance.json.
func (b *Backend) Create(_ context.Context, s InstanceSpec) (string, error) {
	b.imgMu.RLock()
	defer b.imgMu.RUnlock()
	rootfs, ok := b.src.Lookup(s.Image)
	if !ok {
		return "", notFound()
	}
	id, err := newInstanceID()
	if err != nil {
		return "", err
	}
	// Held until the instance is registered (lookup): Sweep never sees
	// its run dir as neither.
	defer b.runs.hold(id)()
	cid, err := b.cids.Reserve(func() map[uint32]bool { return stateCIDs(b.dir) })
	if err != nil {
		return "", err
	}
	in := &instance{
		id: id, spec: s, rootfs: rootfs, rd: runDir(b.dir, id), op: make(chan struct{}, 1), cid: cid,
		logs: newLogHub(),
	}
	in.st = InstanceState{
		Kind: KindInstance, RuntimeID: s.RuntimeID, SpecHash: s.SpecHash, CID: cid,
		QMPSocket: qmpSocket(b.dir, cid), AgentVersion: b.agentVersion,
	}
	for _, m := range s.Mounts {
		in.st.Shares = append(in.st.Shares, m.Source)
	}
	if err := b.runs.create(in.rd, in.st); err != nil {
		_ = os.RemoveAll(in.rd)
		b.cids.Release(cid)
		return "", err
	}
	b.mu.Lock()
	b.instances[id] = in
	b.mu.Unlock()
	return id, nil
}

func (b *Backend) lookup(id string) *instance {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.instances[id]
}

// Inspect returns the state of instance id.
func (b *Backend) Inspect(_ context.Context, id string) (Info, error) {
	in := b.lookup(id)
	if in == nil {
		return Info{}, notFound()
	}
	return b.info(in), nil
}

func (b *Backend) info(in *instance) Info {
	if r := b.runOf(in); r != nil {
		b.qemuGone(r) // a qemu that is gone is a crash now, not when its watcher runs
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	i := Info{
		ID: in.id, State: stateCreated, Port: in.spec.Port, ImageDigest: in.rootfs.Digest,
		User: in.rootfs.Config.User, Labels: in.spec.Labels,
	}
	if r := in.run; r != nil && (r.started || r.exited) {
		i.StartedAt, i.FinishedAt, i.ExitCode = r.startedAt, r.finishedAt, r.exitCode
		i.Running = r.started && !r.exited
		i.State = stateExited
		if i.Running {
			i.State = stateRunning
		}
	}
	return i
}

// List returns every instance recorded in <dir>/run/*/instance.json (Kind
// instance only), sorted by id. A state dir this backend did not create (a
// leftover of an earlier agent, before Sweep) is reported as exited.
func (b *Backend) List(_ context.Context) ([]Info, error) {
	entries, err := os.ReadDir(filepath.Join(b.dir, "run"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var out []Info
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		st, err := readState(filepath.Join(b.dir, "run", e.Name()))
		if (err != nil && !errors.Is(err, errStateFormat)) || st.Kind != KindInstance {
			continue
		}
		if in := b.lookup(e.Name()); in != nil {
			out = append(out, b.info(in))
			continue
		}
		out = append(out, Info{ID: e.Name(), State: stateExited, ExitCode: -1, StartedAt: st.StartedAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Kill SIGKILLs the instance's processes.
func (b *Backend) Kill(ctx context.Context, id string) error {
	in := b.lookup(id)
	if in == nil {
		return notFound()
	}
	if err := in.lock(ctx); err != nil {
		return err
	}
	defer in.unlock()
	if r := b.runOf(in); r != nil {
		b.killRun(ctx, r)
	}
	return nil
}

// Remove kills the instance if it is alive, removes its run and sock dirs,
// then releases its CID.
func (b *Backend) Remove(ctx context.Context, id string) error {
	in := b.lookup(id)
	if in == nil {
		return notFound()
	}
	if err := in.lock(ctx); err != nil {
		return err
	}
	defer in.unlock()
	if r := b.runOf(in); r != nil {
		b.killRun(ctx, r)
	}
	b.mu.Lock()
	cid := in.cid
	b.mu.Unlock()
	err := errors.Join(os.RemoveAll(in.rd), os.RemoveAll(sockDir(b.dir, cid)))
	if err != nil {
		return err
	}
	b.mu.Lock()
	delete(b.instances, id)
	for eid, e := range b.execs {
		if e.in == in {
			delete(b.execs, eid)
		}
	}
	b.mu.Unlock()
	in.logs.closeAll()
	b.cids.Release(cid)
	return nil
}

// stopAction is what the agent's stop does with one instance: the one
// decision point (a later "detach" step adds a value).
type stopAction int

const actionStop stopAction = iota

// agentStopAction decides what the agent's stop does with in.
func agentStopAction(*instance) stopAction { return actionStop }

// CloseAll handles every instance on agent stop by agentStopAction, in
// parallel. When ctx expires, every qemu and helper still alive is
// SIGKILLed before CloseAll returns.
func (b *Backend) CloseAll(ctx context.Context) {
	b.mu.Lock()
	ins := make([]*instance, 0, len(b.instances))
	for _, in := range b.instances {
		ins = append(ins, in)
	}
	b.mu.Unlock()
	var wg sync.WaitGroup
	for _, in := range ins {
		if agentStopAction(in) != actionStop {
			continue
		}
		wg.Go(func() { _ = b.Stop(ctx, in.id, agentStopGrace) })
	}
	wg.Wait()
	if ctx.Err() == nil {
		return
	}
	// A Stop that did not get the instance (another operation held it)
	// gave up on ctx: kill what is still alive without waiting.
	for _, in := range ins {
		if r := b.runOf(in); r != nil {
			for _, p := range b.procsOf(r) {
				p.kill()
			}
		}
	}
}

// VCPUs is the vCPU count of a CPU limit in nano CPUs: max(1, ceil(n/1e9)).
func VCPUs(nanoCPUs int64) int {
	if nanoCPUs <= 0 {
		return 1
	}
	return int((nanoCPUs + 1e9 - 1) / 1e9)
}

// argv is the workload's argv: the image Entrypoint, then args if given,
// else the image Cmd.
func argv(cfg ImageConfig, args []string) []string {
	out := append([]string(nil), cfg.Entrypoint...)
	if len(args) > 0 {
		return append(out, args...)
	}
	return append(out, cfg.Cmd...)
}
