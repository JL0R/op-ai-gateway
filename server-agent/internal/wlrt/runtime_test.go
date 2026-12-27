package wlrt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wlrt/docker"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- fake clock ----

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c    *fakeClock
	at   time.Time
	f    func()
	dead bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	if t.dead {
		return false
	}
	t.dead = true
	return true
}

// Advance moves the clock and fires every due timer in deadline order, each
// synchronously (a runtime timer posts its closure to the owner, so it has
// been received by the time Advance returns).
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var due *fakeTimer
		for _, t := range c.timers {
			if !t.dead && !t.at.After(c.now) && (due == nil || t.at.Before(due.at)) {
				due = t
			}
		}
		if due != nil {
			due.dead = true
		}
		live := c.timers[:0]
		for _, t := range c.timers {
			if !t.dead {
				live = append(live, t)
			}
		}
		c.timers = live
		c.mu.Unlock()
		if due == nil {
			return
		}
		due.f()
	}
}

// ---- fake docker ----

type fakeCtr struct {
	id, name, image, network string
	labels                   map[string]string
	running                  bool
	exit                     int
	port                     int
	env                      []string
	mounts                   []docker.Mount
}

type fakeDocker struct {
	mu           sync.Mutex
	ctrs         map[string]*fakeCtr
	nets         map[string]bool
	images       map[string]bool
	calls        []string
	seq          int
	healthy      bool
	healthCalls  int
	logStream    io.ReadCloser // handed out by the next Logs call
	stats        docker.Stats
	logQueue     []io.ReadCloser // handed out first, one per Logs call
	logCalls     int
	logStdout    []bool        // the stdout flag of every Logs call
	attached     []*fakeAttach // every Attach (stdio_relay_test.go)
	stderrQueue  []*fakeStderr // handed out one per AttachStderr call
	stderrOf     map[string][]*fakeStderr
	restartGate  chan struct{} // when set, Restart holds the process stopped until it closes
	inspectHold  chan struct{} // when set, Inspect answers only once it closes (state read before)
	inspectsHeld int
	statsCalls   []string
	createErr    error
	listErr      error
	exitOnStart  bool          // Start runs the container, which exits at once with code 1
	listGate     chan struct{} // when set, ListLabelled waits for it
	pullGate     chan struct{} // when set, Pull waits for it (or ctx)
	startGate    chan struct{} // when set, Start waits for it (or ctx)
	stopGate     chan struct{} // when set, Stop records the call, then waits for it (or ctx)
	stopErr      error         // when set, Stop records the call and fails with it
	killErr      error         // when set, Kill records the call and fails with it
	removeErr    error         // when set, Remove records the call and fails with it
	// onCreateErr runs (under mu) when createErr is returned: it lets a test
	// leave a half-created container behind, as a failed cleanup does.
	onCreateErr func(name string, cfg docker.CreateConfig)
	// onRemoveImage runs (under no lock) at the start of every RemoveImage.
	onRemoveImage func()
	// Volumes (volumes_test.go): the exit code of every Exec, the user the
	// image configures (Inspect), a Pause failure, and the hook run at every
	// Pause and Unpause (under no lock). execHang makes every Exec block
	// until its context ends (the exec stays running: ExecRunning reports
	// it until execDone), unpauseErr fails every Unpause.
	execCode   int
	imageUser  string
	pauseErr   error
	unpauseErr error
	onPause    func(id string, pausing bool)
	execHang   bool
	execSeq    int
	execLive   map[string]bool
	// execRunningErr fails every ExecRunning.
	execRunningErr error
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{ctrs: map[string]*fakeCtr{}, nets: map[string]bool{}, images: map[string]bool{}, healthy: true}
}

func (f *fakeDocker) record(s string) { f.calls = append(f.calls, s) }

func (f *fakeDocker) callsWith(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeDocker) allCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeDocker) Pull(ctx context.Context, image, _ string) error {
	f.mu.Lock()
	gate := f.pullGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("pull " + image)
	f.images[image] = true
	return nil
}

func (f *fakeDocker) CreateNetwork(_ context.Context, name string, _ map[string]string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("mknet " + name)
	if f.nets[name] {
		return "", &docker.Error{Reason: docker.ReasonDaemonError}
	}
	f.nets[name] = true
	return "net-" + name, nil
}

func (f *fakeDocker) RemoveNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("rmnet " + name)
	if !f.nets[name] {
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	delete(f.nets, name)
	return nil
}

func (f *fakeDocker) Create(_ context.Context, name string, cfg docker.CreateConfig) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create " + name)
	if f.createErr != nil {
		err := f.createErr
		f.createErr = nil
		if f.onCreateErr != nil {
			f.onCreateErr(name, cfg)
		}
		return "", err
	}
	if !strings.HasPrefix(cfg.HostConfig.NetworkMode, docker.NetworkPrefix) || !f.nets[cfg.HostConfig.NetworkMode] {
		return "", &docker.Error{Reason: docker.ReasonDaemonError}
	}
	if !f.images[cfg.Image] {
		return "", &docker.Error{Reason: docker.ReasonNotFound}
	}
	for _, c := range f.ctrs {
		if c.name == name {
			return "", &docker.Error{Reason: docker.ReasonDaemonError}
		}
	}
	f.seq++
	id := fmt.Sprintf("d%04d", f.seq)
	f.ctrs[id] = &fakeCtr{id: id, name: name, image: cfg.Image, network: cfg.HostConfig.NetworkMode, labels: cfg.Labels, env: cfg.Env, mounts: cfg.HostConfig.Mounts}
	return id, nil
}

func (f *fakeDocker) Start(ctx context.Context, id string) error {
	f.mu.Lock()
	gate := f.startGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start " + id)
	c := f.ctrs[id]
	if c == nil {
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	c.running = !f.exitOnStart
	if f.exitOnStart {
		c.exit = 1
	}
	f.seq++
	c.port = 40000 + f.seq
	return nil
}

func (f *fakeDocker) Stop(ctx context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	f.record("stop " + id)
	gate, stopErr := f.stopGate, f.stopErr
	f.mu.Unlock()
	if stopErr != nil {
		return stopErr
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.ctrs[id]
	if c == nil {
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	c.running = false
	return nil
}

func (f *fakeDocker) Kill(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("kill " + id)
	if f.killErr != nil {
		return f.killErr
	}
	c := f.ctrs[id]
	if c == nil {
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	c.running = false
	return nil
}

func (f *fakeDocker) Remove(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("remove " + id)
	if f.removeErr != nil {
		return f.removeErr
	}
	if f.ctrs[id] == nil {
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	delete(f.ctrs, id)
	return nil
}

func (f *fakeDocker) Inspect(ctx context.Context, id string) (docker.ContainerInfo, error) {
	f.mu.Lock()
	info, err := f.inspectLocked(id)
	hold := f.inspectHold
	if hold != nil {
		f.inspectsHeld++
	}
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
		}
	}
	return info, err
}

func (f *fakeDocker) inspectLocked(id string) (docker.ContainerInfo, error) {
	c := f.ctrs[id]
	if c == nil {
		return docker.ContainerInfo{}, &docker.Error{Reason: docker.ReasonNotFound}
	}
	st := "exited"
	if c.running {
		st = "running"
	}
	digest := ""
	if i := strings.LastIndexByte(c.image, '@'); i >= 0 {
		digest = c.image[i+1:]
	}
	port := c.port
	if !c.running {
		port = 0 // Docker publishes no port for a stopped container
	}
	return docker.ContainerInfo{ID: c.id, State: st, Running: c.running, ExitCode: c.exit, HostPort: port, ImageDigest: digest, Labels: c.labels, User: f.imageUser}, nil
}

func (f *fakeDocker) ListLabelled(ctx context.Context, label string) ([]docker.ContainerSummary, error) {
	f.mu.Lock()
	gate := f.listGate
	f.mu.Unlock()
	if gate != nil && label == "op.workload=1" {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("list " + label)
	if f.listErr != nil {
		return nil, f.listErr
	}
	k, v, hasV := strings.Cut(label, "=")
	var out []docker.ContainerSummary
	ids := make([]string, 0, len(f.ctrs))
	for id := range f.ctrs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		c := f.ctrs[id]
		got, ok := c.labels[k]
		if !ok || (hasV && got != v) {
			continue
		}
		out = append(out, docker.ContainerSummary{ID: c.id, Names: []string{"/" + c.name}, Image: c.image, Labels: c.labels})
	}
	return out, nil
}

func (f *fakeDocker) Logs(_ context.Context, _ string, _ time.Time, stdout bool) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logCalls++
	f.logStdout = append(f.logStdout, stdout)
	if len(f.logQueue) > 0 {
		rc := f.logQueue[0]
		f.logQueue = f.logQueue[1:]
		return rc, nil
	}
	if f.logStream != nil {
		rc := f.logStream
		f.logStream = nil
		return rc, nil
	}
	return io.NopCloser(strings.NewReader("")), nil
}

func (f *fakeDocker) Stats(_ context.Context, id string) (docker.Stats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statsCalls = append(f.statsCalls, id)
	return f.stats, nil
}

func (f *fakeDocker) logAttaches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logCalls
}

func (f *fakeDocker) logFlags() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.logStdout...)
}

func (f *fakeDocker) statsFor() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.statsCalls...)
}

func (f *fakeDocker) setStats(s docker.Stats) {
	f.mu.Lock()
	f.stats = s
	f.mu.Unlock()
}

func (f *fakeDocker) RemoveImage(_ context.Context, ref string) error {
	f.mu.Lock()
	hook := f.onRemoveImage
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("rmi " + ref)
	delete(f.images, ref)
	return nil
}

func (f *fakeDocker) health(_ context.Context, _, _ string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.healthCalls++
	return f.healthy
}

func (f *fakeDocker) setHealthy(v bool) {
	f.mu.Lock()
	f.healthy = v
	f.mu.Unlock()
}

func (f *fakeDocker) probes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.healthCalls
}

// crash makes the container exit with code.
func (f *fakeDocker) crash(id string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.ctrs[id]; c != nil {
		c.running = false
		c.exit = code
	}
}

func (f *fakeDocker) seed(c *fakeCtr) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ctrs[c.id] = c
	f.images[c.image] = true
	if c.network != "" {
		f.nets[c.network] = true
	}
}

func (f *fakeDocker) has(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctrs[id] != nil
}

func (f *fakeDocker) hasNet(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nets[name]
}

func (f *fakeDocker) hasImage(ref string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.images[ref]
}

func (f *fakeDocker) running() []*fakeCtr {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*fakeCtr
	for _, c := range f.ctrs {
		if c.running {
			cp := *c
			out = append(out, &cp)
		}
	}
	return out
}

// ---- harness ----

const testImage = "ghcr.io/acme/tool" + testDigest

type harness struct {
	t   *testing.T
	r   *Runtime
	clk *fakeClock
	fd  *fakeDocker
}

func newHarness(t *testing.T, fd *fakeDocker, mut func(*Options)) *harness {
	t.Helper()
	clk := newFakeClock()
	o := Options{
		Docker:             fd,
		AllowGatewayImages: true,
		MaxContainers:      8,
		MemoryReserveMB:    1024,
		AvailableMemoryMB:  func() int { return 16384 },
		GOOS:               "linux",
		Now:                clk.Now,
		clock:              clk,
		healthCheck:        fd.health,
	}
	if mut != nil {
		mut(&o)
	}
	r := New(o)
	t.Cleanup(r.Close)
	return &harness{t: t, r: r, clk: clk, fd: fd}
}

// adv advances the clock and waits until the owner has run what fired.
func (h *harness) adv(d time.Duration) {
	h.clk.Advance(d)
	h.r.call(func() { /* barrier */ })
}

func wspec(id, mode string) ContainerSpec {
	port := 8080
	return ContainerSpec{
		ID: id, Slug: id, Name: id, Image: testImage, Port: &port, HealthPath: "/health",
		Args: []string{}, Env: map[string]string{}, Secrets: map[string]string{"TOKEN": "s3cr3t-value"},
		MemoryMB: 256, Mode: mode, IdleTimeoutSeconds: 60, StartupTimeoutSeconds: 30, SpecHash: "h1-" + id,
	}
}

func docOf(specs ...ContainerSpec) Document {
	return Document{ETag: "e", RouterPort: 8790, Containers: specs}
}

func (h *harness) status(id string) (sample.WorkloadContainerStatus, bool) {
	for _, s := range h.r.Status() {
		if s.ID == id {
			return s, true
		}
	}
	return sample.WorkloadContainerStatus{}, false
}

func (h *harness) waitFor(what string, ok func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s (status %+v, calls %v)", what, h.r.Status(), h.fd.allCalls())
}

// waitInstanceGone waits until instance key of definition id is gone on both
// sides: its container and network removed in Docker AND the runtime done with
// it. The stop pipeline runs off the runtime's loop and posts its completion
// (stopDone) back to it, so Docker can be clean a moment before the runtime
// drops the instance (still listed as stopping, still answering
// instance_stopping); a test that asserts the runtime's view right after the
// Docker side settles would race that hand-off.
func (h *harness) waitInstanceGone(id, key string) {
	h.t.Helper()
	name := "op-wl-" + id + "-u-" + key
	h.waitFor("instance "+key+" gone", func() bool {
		if h.fd.byName(name) != nil || h.fd.hasNet(name) {
			return false
		}
		st, _ := h.status(id)
		for _, in := range st.Instances {
			if in.Key == key {
				return false
			}
		}
		return true
	})
}

func (h *harness) waitState(id, state string) sample.WorkloadContainerStatus {
	h.t.Helper()
	var got sample.WorkloadContainerStatus
	h.waitFor(id+" "+state, func() bool {
		s, ok := h.status(id)
		got = s
		return ok && s.State == state
	})
	return got
}

// settled is a negative-assertion barrier: give async Docker work a moment,
// then run one owner round trip.
func (h *harness) settled() {
	time.Sleep(20 * time.Millisecond)
	h.r.call(func() { /* barrier */ })
}

type ensureRes struct {
	addr    string
	release func()
	err     error
}

func (h *harness) ensureAsync(id string) chan ensureRes {
	ch := make(chan ensureRes, 1)
	go func() {
		addr, rel, err := h.r.Ensure(context.Background(), id)
		ch <- ensureRes{addr, rel, err}
	}()
	return ch
}

func recvEnsure(t *testing.T, ch chan ensureRes) ensureRes {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("Ensure did not return")
		return ensureRes{}
	}
}

// ---- tests ----

func TestPinnedStartsOnApply(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("a", "pinned")))
	st := h.waitState("a", StateRunning)

	run := fd.running()
	if len(run) != 1 {
		t.Fatalf("running containers = %d, want 1", len(run))
	}
	c := run[0]
	if c.network != "op-wl-a" || !fd.hasNet("op-wl-a") {
		t.Fatalf("network = %q", c.network)
	}
	if c.labels["op.workload"] != "1" || c.labels["op.workload.container"] != "a" || c.labels["op.workload.spec"] != "h1-a" {
		t.Fatalf("labels = %v", c.labels)
	}
	if st.DockerID != c.id || st.ImageDigest != strings.TrimPrefix(testDigest, "@") || st.Since.IsZero() {
		t.Fatalf("status = %+v", st)
	}
	if got := fd.callsWith("pull "); len(got) != 1 {
		t.Fatalf("pulls = %v, want one (the image was missing)", got)
	}
}

func TestManualRunsOnlyWhenForced(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := wspec("m", "manual")
	h.r.Apply(docOf(s))
	h.settled()
	if st, _ := h.status("m"); st.State != StateStopped {
		t.Fatalf("manual without force_running: %+v", st)
	}
	if len(fd.callsWith("create ")) != 0 {
		t.Fatal("manual container created without force_running")
	}
	_, _, err := h.r.Ensure(context.Background(), "m")
	var u ErrUnavailable
	if !errors.As(err, &u) {
		t.Fatalf("Ensure on manual = %v, want ErrUnavailable", err)
	}

	s.AdminState = "force_running"
	h.r.Apply(docOf(s))
	h.waitState("m", StateRunning)

	s.AdminState = ""
	h.r.Apply(docOf(s))
	h.waitState("m", StateStopped)
	if len(fd.running()) != 0 {
		t.Fatal("manual container still running after force_running was cleared")
	}
}

func TestForceStoppedStops(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := wspec("a", "pinned")
	h.r.Apply(docOf(s))
	st := h.waitState("a", StateRunning)

	s.AdminState = "force_stopped"
	h.r.Apply(docOf(s))
	st2 := h.waitState("a", StateStopped)
	if st2.Reason != "force_stopped" {
		t.Fatalf("reason = %q", st2.Reason)
	}
	h.waitFor("container removed", func() bool { return !fd.has(st.DockerID) && !fd.hasNet("op-wl-a") })
	_, _, err := h.r.Ensure(context.Background(), "a")
	var u ErrUnavailable
	if !errors.As(err, &u) || u.Reason != "force_stopped" {
		t.Fatalf("Ensure = %v, want ErrUnavailable{force_stopped}", err)
	}
	h.adv(5 * time.Minute)
	h.settled()
	if len(fd.callsWith("start ")) != 1 {
		t.Fatalf("force_stopped container was started again: %v", fd.callsWith("start "))
	}
}

func TestOnDemandStartsOnEnsureAndIdlesOut(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("o", "on_demand")))
	h.settled()
	if len(fd.callsWith("create ")) != 0 {
		t.Fatal("on_demand container started without a request")
	}
	res := recvEnsure(t, h.ensureAsync("o"))
	if res.err != nil {
		t.Fatalf("Ensure: %v", res.err)
	}
	run := fd.running()
	if len(run) != 1 || res.addr != "127.0.0.1:"+strconv.Itoa(run[0].port) {
		t.Fatalf("addr = %q, running = %+v", res.addr, run)
	}
	pin := h.r.Open("o")
	res.release()
	res.release() // idempotent

	// The open connection keeps it up far past the idle timeout.
	for range 10 {
		h.adv(15 * time.Second)
	}
	h.settled()
	if st, _ := h.status("o"); st.State != StateRunning {
		t.Fatalf("pinned by an open connection, but %+v", st)
	}

	pin()
	for range 5 {
		h.adv(15 * time.Second)
	}
	h.waitState("o", StateStopped)
	h.waitFor("container and network removed", func() bool { return len(fd.running()) == 0 && !fd.hasNet("op-wl-o") })

	// A later request starts it again.
	res = recvEnsure(t, h.ensureAsync("o"))
	if res.err != nil {
		t.Fatalf("second Ensure: %v", res.err)
	}
	res.release()
}

func TestEnsureTimesOutWhenNeverHealthy(t *testing.T) {
	fd := newFakeDocker()
	fd.setHealthy(false)
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("o", "on_demand")))
	ch := h.ensureAsync("o")
	h.waitFor("first health probe", func() bool { return fd.probes() >= 1 })
	h.adv(29 * time.Second)
	select {
	case r := <-ch:
		t.Fatalf("Ensure returned before the startup timeout: %+v", r)
	default:
	}
	h.adv(1 * time.Second)
	res := recvEnsure(t, ch)
	if !errors.Is(res.err, ErrStartTimeout) {
		t.Fatalf("Ensure = %v, want ErrStartTimeout", res.err)
	}
	st := h.waitState("o", StateBackoff)
	if st.Reason != "start_timeout" {
		t.Fatalf("reason = %q", st.Reason)
	}
	h.waitFor("never-ready container removed", func() bool { return len(fd.running()) == 0 })
}

func TestCrashBackoffEscalatesAndResets(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("p", "pinned")))
	st := h.waitState("p", StateRunning)
	starts := func() int { return len(fd.callsWith("start ")) }

	crashAndWait := func(dockerID string, wantDelay time.Duration) {
		t.Helper()
		// An Inspect dispatched by an earlier monitor tick may still be in
		// flight and would report the pre-crash state; let it land first.
		h.waitFor("no inspect in flight", func() bool {
			var busy bool
			h.r.call(func() { busy = h.r.ctrs["p"].inspectBusy })
			return !busy
		})
		fd.crash(dockerID, 3)
		h.adv(monitorInterval)
		b := h.waitState("p", StateBackoff)
		if b.ExitCode == nil || *b.ExitCode != 3 {
			t.Fatalf("exit code = %v", b.ExitCode)
		}
		n := starts()
		h.adv(wantDelay - time.Millisecond)
		h.settled()
		if starts() != n {
			t.Fatalf("restarted before the %v backoff elapsed", wantDelay)
		}
		h.adv(time.Millisecond)
		h.waitFor("restart", func() bool {
			s, _ := h.status("p")
			return starts() == n+1 && s.State == StateRunning
		})
	}

	crashAndWait(st.DockerID, 1*time.Second)
	st, _ = h.status("p")
	crashAndWait(st.DockerID, 2*time.Second)
	st, _ = h.status("p")
	crashAndWait(st.DockerID, 4*time.Second)
	st, _ = h.status("p")
	if st.Restarts != 3 {
		t.Fatalf("restarts = %d, want 3", st.Restarts)
	}

	// A stable run resets the streak.
	h.adv(stableRunThreshold)
	st, _ = h.status("p")
	crashAndWait(st.DockerID, 1*time.Second)
}

func TestAdmissionWaitThenStartFailed(t *testing.T) {
	t.Run("max containers", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, func(o *Options) { o.MaxContainers = 1 })
		h.r.Apply(docOf(wspec("a", "pinned")))
		h.waitState("a", StateRunning)
		h.r.Apply(docOf(wspec("a", "pinned"), wspec("b", "pinned")))
		st := h.waitState("b", StateStarting)
		if st.Reason != ReasonAdmissionWait {
			t.Fatalf("reason = %q", st.Reason)
		}
		h.adv(30 * time.Second)
		st = h.waitState("b", StateStartFailed)
		if st.Reason != ReasonAdmissionWait {
			t.Fatalf("start_failed reason = %q", st.Reason)
		}
		if got := fd.callsWith("create op-wl-b"); len(got) != 0 {
			t.Fatalf("b was created: %v", got)
		}
	})
	t.Run("memory", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, func(o *Options) { o.AvailableMemoryMB = func() int { return 1024 + 255 } })
		h.r.Apply(docOf(wspec("o", "pinned")))
		ch := h.ensureAsync("o")
		waitWaiters(h, "o", 1)
		st := h.waitState("o", StateStarting)
		if st.Reason != ReasonAdmissionWait {
			t.Fatalf("reason = %q", st.Reason)
		}
		h.adv(30 * time.Second)
		if res := recvEnsure(t, ch); !errors.Is(res.err, ErrStartTimeout) {
			t.Fatalf("Ensure = %v", res.err)
		}
		h.waitState("o", StateStartFailed)
	})
	t.Run("memory on_demand", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, func(o *Options) { o.AvailableMemoryMB = func() int { return 1024 + 255 } })
		h.r.Apply(docOf(wspec("o", "on_demand")))
		ch := h.ensureAsync("o")
		waitWaiters(h, "o", 1)
		if st := h.waitState("o", StateStarting); st.Reason != ReasonAdmissionWait {
			t.Fatalf("reason = %q", st.Reason)
		}
		h.adv(30 * time.Second)
		if res := recvEnsure(t, ch); !errors.Is(res.err, ErrStartTimeout) {
			t.Fatalf("Ensure = %v", res.err)
		}
		if st := h.waitState("o", StateStartFailed); st.Reason != ReasonAdmissionWait {
			t.Fatalf("start_failed reason = %q", st.Reason)
		}
	})
	t.Run("zero max means default", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, func(o *Options) { o.MaxContainers = 0 })
		h.r.Apply(docOf(wspec("a", "pinned")))
		h.waitState("a", StateRunning)
	})
}

func TestImageNotPermitted(t *testing.T) {
	t.Run("not allowed", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, func(o *Options) {
			o.AllowGatewayImages = false
			o.AllowedImages = []string{"ghcr.io/acme/other"}
		})
		h.r.Apply(docOf(wspec("a", "pinned")))
		st := h.waitState("a", StateNotPermitted)
		if st.Reason != ReasonImageNotAllowed {
			t.Fatalf("reason = %q", st.Reason)
		}
		_, _, err := h.r.Ensure(context.Background(), "a")
		var u ErrUnavailable
		if !errors.As(err, &u) || u.Reason != "not_permitted" {
			t.Fatalf("Ensure = %v", err)
		}
		if len(fd.callsWith("create ")) != 0 || len(fd.callsWith("pull ")) != 0 {
			t.Fatalf("docker used for a refused image: %v", fd.allCalls())
		}
	})
	t.Run("digest required", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, nil)
		s := wspec("a", "pinned")
		s.Image = "ghcr.io/acme/tool:latest"
		h.r.Apply(docOf(s))
		if st := h.waitState("a", StateNotPermitted); st.Reason != ReasonImageDigestRequired {
			t.Fatalf("reason = %q", st.Reason)
		}
	})
	t.Run("windows", func(t *testing.T) {
		h := newHarness(t, newFakeDocker(), func(o *Options) { o.GOOS = "windows"; o.Docker = nil })
		h.r.Apply(docOf(wspec("a", "pinned"), wspec("b", "on_demand")))
		for _, id := range []string{"a", "b"} {
			if st := h.waitState(id, StateNotPermitted); st.Reason != ReasonUnsupportedOS {
				t.Fatalf("%s reason = %q", id, st.Reason)
			}
		}
	})
	t.Run("running container stops when its new image is refused", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, func(o *Options) { o.AllowGatewayImages = false; o.AllowedImages = []string{"ghcr.io/acme/tool"} })
		s := wspec("a", "pinned")
		h.r.Apply(docOf(s))
		h.waitState("a", StateRunning)
		s.Image = "ghcr.io/evil/tool" + testDigest
		s.SpecHash = "h2"
		h.r.Apply(docOf(s))
		h.waitState("a", StateNotPermitted)
		h.waitFor("old container stopped", func() bool { return len(fd.running()) == 0 })
	})
}

func TestSpecHashChangeRestartsOnlyOnChange(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := wspec("a", "pinned")
	h.r.Apply(docOf(s))
	first := h.waitState("a", StateRunning)

	same := s
	same.Name = "renamed"
	doc := docOf(same)
	doc.ETag = "e2"
	h.r.Apply(doc)
	h.r.Apply(doc)
	h.settled()
	if got := fd.callsWith("start "); len(got) != 1 {
		t.Fatalf("same hash restarted the container: %v", got)
	}
	if len(fd.callsWith("stop ")) != 0 {
		t.Fatal("same hash stopped the container")
	}

	changed := s
	changed.SpecHash = "h2"
	h.r.Apply(docOf(changed))
	h.waitFor("restart with the new spec", func() bool {
		st, _ := h.status("a")
		return st.State == StateRunning && st.DockerID != first.DockerID
	})
	if fd.has(first.DockerID) {
		t.Fatal("old container still present")
	}
	run := fd.running()
	if len(run) != 1 || run[0].labels["op.workload.spec"] != "h2" {
		t.Fatalf("running = %+v", run)
	}
	h.settled()
	if got := fd.callsWith("start "); len(got) != 2 {
		t.Fatalf("starts = %v, want exactly two", got)
	}
}

func TestRemoveFromDocumentCleansUp(t *testing.T) {
	fd := newFakeDocker()
	other := "ghcr.io/acme/shared" + testDigest
	preexisting := "ghcr.io/acme/mine" + testDigest
	fd.seed(&fakeCtr{id: "x-unrelated", name: "unrelated", image: preexisting})
	h := newHarness(t, fd, nil)

	a := wspec("a", "pinned") // pulled by the runtime, referenced only by a
	b := wspec("b", "pinned") // shares an image with c
	b.Image = other
	c := wspec("c", "pinned")
	c.Image = other
	d := wspec("d", "pinned") // image was already present: never removed
	d.Image = preexisting
	h.r.Apply(docOf(a, b, c, d))
	for _, id := range []string{"a", "b", "c", "d"} {
		h.waitState(id, StateRunning)
	}
	stA, _ := h.status("a")

	h.r.Apply(docOf(c))
	h.waitFor("a, b, d gone from the status", func() bool { return len(h.r.Status()) == 1 })
	h.waitFor("a cleaned up", func() bool {
		return !fd.has(stA.DockerID) && !fd.hasNet("op-wl-a") && !fd.hasImage(testImage)
	})
	h.waitFor("b and d networks removed", func() bool { return !fd.hasNet("op-wl-b") && !fd.hasNet("op-wl-d") })
	h.settled()
	if !fd.hasImage(other) {
		t.Fatal("image still referenced by c was removed")
	}
	if !fd.hasImage(preexisting) || len(fd.callsWith("rmi "+preexisting)) != 0 {
		t.Fatal("an image the runtime did not pull was removed")
	}
	if !fd.has("x-unrelated") {
		t.Fatal("unlabelled container touched")
	}

	// An Ensure for a removed container is ErrNotFound.
	if _, _, err := h.r.Ensure(context.Background(), "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Ensure = %v, want ErrNotFound", err)
	}
}

func TestAdoptMatchingAndRemoveStale(t *testing.T) {
	fd := newFakeDocker()
	lbl := func(id, hash string) map[string]string {
		return map[string]string{"op.workload": "1", "op.workload.container": id, "op.workload.spec": hash}
	}
	fd.seed(&fakeCtr{id: "keep", name: "op-wl-a", image: testImage, network: "op-wl-a", labels: lbl("a", "h1-a"), running: true, port: 41001})
	fd.seed(&fakeCtr{id: "stale", name: "op-wl-b", image: testImage, network: "op-wl-b", labels: lbl("b", "old"), running: true, port: 41002})
	fd.seed(&fakeCtr{id: "orphan", name: "op-wl-z", image: testImage, network: "op-wl-z", labels: lbl("z", "x"), running: true, port: 41003})
	fd.seed(&fakeCtr{id: "foreign", name: "someone-else", image: "nginx" + testDigest, running: true, port: 41004})

	h := newHarness(t, fd, nil)
	// Nothing destructive before the first Apply.
	h.adv(2 * time.Minute)
	h.settled()
	if calls := fd.allCalls(); len(calls) != 0 {
		t.Fatalf("docker calls before the first Apply: %v", calls)
	}

	h.r.Apply(docOf(wspec("a", "pinned"), wspec("b", "pinned")))
	st := h.waitState("a", StateRunning)
	if st.DockerID != "keep" {
		t.Fatalf("a not adopted: %+v", st)
	}
	stB := h.waitState("b", StateRunning)
	if stB.DockerID == "stale" {
		t.Fatal("stale-hash container adopted")
	}
	h.waitFor("stale and orphan removed", func() bool { return !fd.has("stale") && !fd.has("orphan") && !fd.hasNet("op-wl-z") })
	if !fd.has("keep") || !fd.has("foreign") {
		t.Fatal("adopted or unlabelled container removed")
	}
	for _, c := range fd.allCalls() {
		if strings.HasSuffix(c, " keep") || strings.HasSuffix(c, " foreign") || c == "create op-wl-a" {
			t.Fatalf("adopted or unlabelled container touched: %q", c)
		}
	}
	if got := fd.callsWith("rmnet op-wl-b"); len(got) == 0 {
		t.Fatal("stale container's network not removed")
	}
	if !slices.Contains(fd.allCalls(), "rmnet op-wl-z") {
		t.Fatal("orphan network not removed")
	}
	// The adopted container serves Ensure without a restart.
	res := recvEnsure(t, h.ensureAsync("a"))
	if res.err != nil || res.addr != "127.0.0.1:41001" {
		t.Fatalf("Ensure on adopted = %+v", res)
	}
	res.release()
}

func TestCloseDrainsAndFailsWaiters(t *testing.T) {
	fd := newFakeDocker()
	fd.setHealthy(false)
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("o", "on_demand")))
	ch := h.ensureAsync("o")
	h.waitFor("probe", func() bool { return fd.probes() >= 1 })
	h.r.Close()
	res := recvEnsure(t, ch)
	var u ErrUnavailable
	if !errors.As(res.err, &u) {
		t.Fatalf("Ensure after Close = %v", res.err)
	}
	// Close leaves the containers to the next start's adoption.
	if len(fd.running()) != 1 {
		t.Fatal("Close stopped the containers")
	}
	h.r.Apply(docOf()) // no-op, must not block
	if _, _, err := h.r.Ensure(context.Background(), "o"); err == nil {
		t.Fatal("Ensure after Close succeeded")
	}
}

func TestEnsureContextCancelReleasesPin(t *testing.T) {
	fd := newFakeDocker()
	fd.setHealthy(false)
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("o", "on_demand")))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := h.r.Ensure(ctx, "o")
		done <- err
	}()
	h.waitFor("probe", func() bool { return fd.probes() >= 1 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Ensure = %v", err)
	}
	var waiters int
	h.r.call(func() { waiters = len(h.r.ctrs["o"].waiters) })
	if waiters != 0 {
		t.Fatalf("waiters = %d after cancel", waiters)
	}
}

func TestTransitionsDoorbell(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("a", "pinned")))
	select {
	case <-h.r.Transitions():
	case <-time.After(5 * time.Second):
		t.Fatal("no transition signalled")
	}
}

func TestDockerUnreachableAdoptionRetries(t *testing.T) {
	fd := newFakeDocker()
	fd.listErr = &docker.Error{Reason: docker.ReasonUnreachable}
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("a", "pinned"), wspec("o", "on_demand")))
	h.waitFor("adoption attempt", func() bool { return len(fd.callsWith("list op.workload=1")) >= 1 })
	h.settled()
	_, _, err := h.r.Ensure(context.Background(), "o")
	var u ErrUnavailable
	if !errors.As(err, &u) || u.Reason != ReasonDockerNotUsable {
		t.Fatalf("Ensure = %v, want ErrUnavailable{docker_not_usable}", err)
	}
	for _, id := range []string{"a", "o"} {
		if st, _ := h.status(id); st.Reason != ReasonDockerNotUsable {
			t.Fatalf("%s status while adoption fails = %+v", id, st)
		}
	}
	if len(fd.callsWith("create ")) != 0 {
		t.Fatal("started before the adoption sweep succeeded")
	}
	fd.mu.Lock()
	fd.listErr = nil
	fd.mu.Unlock()
	h.adv(adoptRetryInterval)
	h.waitState("a", StateRunning)
}

// An engine whose API range the client cannot speak says so on every
// container (the waiters still get docker_not_usable), and the containers
// start once a retry negotiates.
func TestDockerAPIUnsupportedNamesTheReason(t *testing.T) {
	fd := newFakeDocker()
	fd.listErr = &docker.Error{Reason: docker.ReasonAPIVersionUnsupported}
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("a", "pinned"), wspec("o", "on_demand")))
	h.waitFor("adoption attempt", func() bool { return len(fd.callsWith("list op.workload=1")) >= 1 })
	h.settled()
	_, _, err := h.r.Ensure(context.Background(), "o")
	var u ErrUnavailable
	if !errors.As(err, &u) || u.Reason != ReasonDockerNotUsable {
		t.Fatalf("Ensure = %v, want ErrUnavailable{docker_not_usable}", err)
	}
	for _, id := range []string{"a", "o"} {
		if st, _ := h.status(id); st.State != StateStopped || st.Reason != docker.ReasonAPIVersionUnsupported {
			t.Fatalf("%s status = %+v, want stopped/%s", id, st, docker.ReasonAPIVersionUnsupported)
		}
	}
	fd.mu.Lock()
	fd.listErr = nil
	fd.mu.Unlock()
	h.adv(adoptRetryInterval)
	h.waitState("a", StateRunning)
	if st, _ := h.status("o"); st.Reason == docker.ReasonAPIVersionUnsupported {
		t.Fatalf("o kept the reason after recovery: %+v", st)
	}
}

func TestStartErrTreatsAnUnsupportedAPIAsDockerNotUsable(t *testing.T) {
	var u ErrUnavailable
	if err := startErr(docker.ReasonAPIVersionUnsupported); !errors.As(err, &u) || u.Reason != ReasonDockerNotUsable {
		t.Fatalf("startErr = %v", err)
	}
}

func TestStartFailureBacksOffAndSweepsLeftover(t *testing.T) {
	fd := newFakeDocker()
	fd.images[testImage] = true
	fd.createErr = &docker.Error{Reason: docker.ReasonLimitsUnsupported, CleanupFailed: true}
	fd.onCreateErr = func(name string, cfg docker.CreateConfig) {
		fd.ctrs["half"] = &fakeCtr{id: "half", name: name + "-half", image: cfg.Image, network: cfg.HostConfig.NetworkMode, labels: cfg.Labels}
	}
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("a", "pinned")))
	st := h.waitState("a", StateBackoff)
	if st.Reason != docker.ReasonLimitsUnsupported {
		t.Fatalf("reason = %q", st.Reason)
	}
	h.waitFor("half-created container swept", func() bool { return !fd.has("half") && !fd.hasNet("op-wl-a") })
	h.adv(backoffBase)
	h.waitState("a", StateRunning)
}

func TestRemovedWhileStartingIsCleanedUp(t *testing.T) {
	fd := newFakeDocker()
	fd.setHealthy(false)
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("a", "pinned")))
	h.waitFor("probe", func() bool { return fd.probes() >= 1 })
	h.r.Apply(docOf())
	h.waitFor("removed", func() bool { return len(h.r.Status()) == 0 && len(fd.running()) == 0 && !fd.hasNet("op-wl-a") })
	// The definition leaves Status at once, but the runtime lets go of its
	// container only in stopDone, posted back to the loop after Docker is clean:
	// wait for that rather than race it.
	var n int
	h.waitFor("owner released the container", func() bool {
		h.r.call(func() { n = len(h.r.ctrs) + len(h.r.timers) })
		return n <= 3
	})
	if n != 3 { // only the idle scan, the monitor and the stats poll remain
		t.Fatalf("owner still holds %d containers+timers", n)
	}
}

func waitWaiters(h *harness, id string, n int) {
	h.t.Helper()
	h.waitFor(fmt.Sprintf("%d waiters on %s", n, id), func() bool {
		var got int
		h.r.call(func() {
			if c := h.r.ctrs[id]; c != nil {
				got = len(c.waiters)
			}
		})
		return got == n
	})
}

func TestEnsureWaiterBoundedDuringBackoff(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("p", "pinned")))
	st := h.waitState("p", StateRunning)
	h.r.call(func() { h.r.ctrs["p"].failures = 6 }) // the next failure backs off 60 s
	fd.crash(st.DockerID, 2)
	h.adv(monitorInterval)
	h.waitState("p", StateBackoff)
	ch := h.ensureAsync("p")
	waitWaiters(h, "p", 1)
	h.adv(29 * time.Second)
	select {
	case r := <-ch:
		t.Fatalf("returned early: %+v", r)
	default:
	}
	h.adv(time.Second)
	if res := recvEnsure(t, ch); !errors.Is(res.err, ErrStartTimeout) {
		t.Fatalf("Ensure = %v, want ErrStartTimeout", res.err)
	}
	if st, _ := h.status("p"); st.State != StateBackoff {
		t.Fatalf("the container's own lifecycle changed: %+v", st)
	}
}

func TestAdoptionFailureAnswersWaiters(t *testing.T) {
	fd := newFakeDocker()
	fd.listGate = make(chan struct{})
	fd.listErr = &docker.Error{Reason: docker.ReasonDaemonError}
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("o", "on_demand")))
	ch := h.ensureAsync("o")
	waitWaiters(h, "o", 1)
	close(fd.listGate)
	res := recvEnsure(t, ch)
	var u ErrUnavailable
	if !errors.As(res.err, &u) || u.Reason != ReasonDockerNotUsable {
		t.Fatalf("Ensure = %v, want ErrUnavailable{docker_not_usable}", res.err)
	}
	if st := h.waitState("o", StateStopped); st.Reason != ReasonDockerNotUsable {
		t.Fatalf("status = %+v", st)
	}
}

func TestRemoveAnswersWaitersNotFound(t *testing.T) {
	fd := newFakeDocker()
	fd.setHealthy(false)
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("o", "on_demand")))
	ch := h.ensureAsync("o")
	h.waitFor("probe", func() bool { return fd.probes() >= 1 })
	h.r.Apply(docOf())
	if res := recvEnsure(t, ch); !errors.Is(res.err, ErrNotFound) {
		t.Fatalf("Ensure = %v, want ErrNotFound", res.err)
	}
}

func TestLongPullExtendsDeadlineWithinCap(t *testing.T) {
	fd := newFakeDocker()
	fd.pullGate = make(chan struct{})
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("o", "on_demand")))
	ch := h.ensureAsync("o")
	h.waitState("o", StatePulling)
	h.adv(100 * time.Second) // well past startup (30 s): the pull extends it
	select {
	case r := <-ch:
		t.Fatalf("returned during the pull: %+v", r)
	default:
	}
	h.adv(469 * time.Second) // 569 s after Ensure, still pulling
	select {
	case r := <-ch:
		t.Fatalf("returned before startup+540 s: %+v", r)
	default:
	}
	h.adv(time.Second) // startup + 540 s: the cap, although still pulling
	if res := recvEnsure(t, ch); !errors.Is(res.err, ErrStartTimeout) {
		t.Fatalf("Ensure = %v, want ErrStartTimeout", res.err)
	}
	close(fd.pullGate)
}

// TestPullEndRetimesDeadline: a waiter whose plain startup deadline passes
// during the pull is answered exactly startup + pull duration after Ensure:
// not at startup (no pull credit), not at the cap (no re-time when the pull
// ends). Start is held so the container's own readiness timer never runs and
// only the waiter's deadline can answer.
func TestPullEndRetimesDeadline(t *testing.T) {
	fd := newFakeDocker()
	fd.pullGate = make(chan struct{})
	fd.startGate = make(chan struct{})
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("o", "on_demand"))) // startup 30 s
	ch := h.ensureAsync("o")
	h.waitState("o", StatePulling)
	h.adv(100 * time.Second) // past the plain 30 s deadline
	close(fd.pullGate)
	h.waitState("o", StateStarting)
	h.waitFor("start called", func() bool { return len(fd.callsWith("create ")) == 2 })
	h.adv(29 * time.Second) // 129 s after Ensure
	select {
	case r := <-ch:
		t.Fatalf("returned before startup + pull: %+v", r)
	default:
	}
	h.adv(time.Second) // 130 s = 30 s startup + 100 s pull
	if res := recvEnsure(t, ch); !errors.Is(res.err, ErrStartTimeout) {
		t.Fatalf("Ensure = %v, want ErrStartTimeout", res.err)
	}
	close(fd.startGate)
}

func TestRestartAfterCrashCountedThroughAdmissionTimeout(t *testing.T) {
	fd := newFakeDocker()
	var mu sync.Mutex
	avail := 16384
	h := newHarness(t, fd, func(o *Options) {
		o.AvailableMemoryMB = func() int { mu.Lock(); defer mu.Unlock(); return avail }
	})
	h.r.Apply(docOf(wspec("p", "pinned")))
	st := h.waitState("p", StateRunning)
	mu.Lock()
	avail = 1100 // the retry after the crash cannot be admitted
	mu.Unlock()
	fd.crash(st.DockerID, 1)
	h.adv(monitorInterval)
	h.waitState("p", StateBackoff)
	h.adv(backoffBase) // retry → admission wait
	h.waitState("p", StateStarting)
	h.adv(30 * time.Second)
	h.waitState("p", StateStartFailed)
	mu.Lock()
	avail = 16384
	mu.Unlock()
	h.adv(backoffDelayFor(2))
	st = h.waitState("p", StateRunning)
	if st.Restarts != 1 {
		t.Fatalf("restarts = %d, want 1 (the crash's restart)", st.Restarts)
	}
}

func TestExitsAtOnceBacksOffToCap(t *testing.T) {
	fd := newFakeDocker()
	fd.exitOnStart = true
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("p", "pinned")))
	starts := func() int { return len(fd.callsWith("start ")) }
	failures := func() (n int) { h.r.call(func() { n = h.r.ctrs["p"].failures }); return n }
	delays := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60}
	for i, d := range delays {
		d *= time.Second
		h.waitFor(fmt.Sprintf("backoff %d", i+1), func() bool {
			st, _ := h.status("p")
			return st.State == StateBackoff && starts() == i+1 && failures() == i+1
		})
		st, _ := h.status("p")
		if st.Reason != ReasonExited || st.ExitCode == nil || *st.ExitCode != 1 {
			t.Fatalf("status = %+v, want exited with code 1", st)
		}
		h.adv(d - time.Millisecond)
		h.settled()
		if starts() != i+1 {
			t.Fatalf("step %d: started before the %v backoff elapsed", i+1, d)
		}
		h.adv(time.Millisecond)
	}
	h.waitFor("last restart", func() bool { return starts() == len(delays)+1 })
	if backoffDelayFor(100) != backoffCap {
		t.Fatalf("cap = %v", backoffDelayFor(100))
	}
}

func TestWaiterOnCrashWhileStarting(t *testing.T) {
	fd := newFakeDocker()
	fd.setHealthy(false)
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("o", "on_demand")))
	ch := h.ensureAsync("o")
	h.waitFor("probe", func() bool { return fd.probes() >= 1 })
	run := fd.running()
	if len(run) != 1 {
		t.Fatalf("running = %+v", run)
	}
	fd.crash(run[0].id, 137)
	h.adv(monitorInterval)
	if res := recvEnsure(t, ch); !errors.Is(res.err, ErrStartTimeout) {
		t.Fatalf("Ensure = %v, want ErrStartTimeout", res.err)
	}
	st := h.waitState("o", StateBackoff)
	if st.ExitCode == nil || *st.ExitCode != 137 || st.Restarts != 0 {
		t.Fatalf("status = %+v", st)
	}
}

func TestEnsureCancelDuringAdmissionWait(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, func(o *Options) { o.MaxContainers = 1 })
	h.r.Apply(docOf(wspec("a", "pinned"), wspec("o", "on_demand")))
	h.waitState("a", StateRunning)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := h.r.Ensure(ctx, "o")
		done <- err
	}()
	h.waitState("o", StateStarting)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Ensure = %v", err)
	}
	h.waitState("o", StateStopped)
	var admitWait, startup bool
	h.r.call(func() {
		c := h.r.ctrs["o"]
		admitWait, startup = c.admitWait, c.startupT != nil
	})
	if admitWait || startup {
		t.Fatalf("admission wait left behind: admitWait=%v startupT=%v", admitWait, startup)
	}
}

func TestUnknownMemoryReadingSkipsMemoryCheck(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, func(o *Options) {
		o.AvailableMemoryMB = func() int { return 0 }
		o.MaxContainers = 1
	})
	h.r.Apply(docOf(wspec("a", "pinned"), wspec("b", "pinned")))
	h.waitState("a", StateRunning)
	if st := h.waitState("b", StateStarting); st.Reason != ReasonAdmissionWait {
		t.Fatalf("count limit not applied: %+v", st)
	}
}

func TestAdmissionTimeoutDoesNotCountRestart(t *testing.T) {
	fd := newFakeDocker()
	avail := 0
	var mu sync.Mutex
	h := newHarness(t, fd, func(o *Options) {
		o.AvailableMemoryMB = func() int { mu.Lock(); defer mu.Unlock(); return avail }
	})
	mu.Lock()
	avail = 1100 // below reserve + 256
	mu.Unlock()
	h.r.Apply(docOf(wspec("p", "pinned")))
	h.waitState("p", StateStarting)
	h.adv(30 * time.Second)
	h.waitState("p", StateStartFailed)
	mu.Lock()
	avail = 16384
	mu.Unlock()
	h.adv(backoffBase)
	st := h.waitState("p", StateRunning)
	if st.Restarts != 0 {
		t.Fatalf("restarts = %d for a container that never ran before", st.Restarts)
	}
}

func TestPendingMemoryCountsOnlyNotYetRunning(t *testing.T) {
	fd := newFakeDocker()
	fd.setHealthy(false) // a stays starting, but its container runs in Docker
	h := newHarness(t, fd, func(o *Options) { o.AvailableMemoryMB = func() int { return 1024 + 300 } })
	a := wspec("a", "pinned")
	b := wspec("b", "pinned")
	h.r.Apply(docOf(a))
	h.waitFor("a probing", func() bool { return fd.probes() >= 1 })
	h.r.Apply(docOf(a, b))
	h.waitFor("b created", func() bool { return len(fd.callsWith("start ")) == 2 })
}

func TestDefaultHealthCheckTCP(t *testing.T) {
	serve := func(t *testing.T, hold bool) string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		var conns []net.Conn
		var mu sync.Mutex
		t.Cleanup(func() {
			mu.Lock()
			defer mu.Unlock()
			for _, c := range conns {
				_ = c.Close()
			}
		})
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				if !hold {
					_ = c.Close() // what Docker's port proxy does with no app behind it
					continue
				}
				mu.Lock()
				conns = append(conns, c)
				mu.Unlock()
			}
		}()
		return ln.Addr().String()
	}
	if defaultHealthCheck(context.Background(), serve(t, false), "") {
		t.Fatal("accept-and-close reported ready")
	}
	if !defaultHealthCheck(context.Background(), serve(t, true), "") {
		t.Fatal("accept-and-hold reported not ready")
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	_ = ln.Close()
	if defaultHealthCheck(context.Background(), addr, "") {
		t.Fatal("refused connection reported ready")
	}
}

func TestDefaultHealthCheckHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusNoContent)
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	addr := strings.TrimPrefix(srv.URL, "http://")
	if !defaultHealthCheck(context.Background(), addr, "/ok") {
		t.Fatal("2xx reported not ready")
	}
	if defaultHealthCheck(context.Background(), addr, "/fail") {
		t.Fatal("5xx reported ready")
	}
	if defaultHealthCheck(context.Background(), addr, "/redirect") {
		t.Fatal("a redirect was followed or counted as ready")
	}
	srv.Close()
	if defaultHealthCheck(context.Background(), addr, "/ok") {
		t.Fatal("closed server reported ready")
	}
}
