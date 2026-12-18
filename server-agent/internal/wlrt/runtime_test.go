package wlrt

import (
	"context"
	"errors"
	"fmt"
	"io"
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
}

type fakeDocker struct {
	mu          sync.Mutex
	ctrs        map[string]*fakeCtr
	nets        map[string]bool
	images      map[string]bool
	calls       []string
	seq         int
	healthy     bool
	healthCalls int
	createErr   error
	listErr     error
	// onCreateErr runs (under mu) when createErr is returned: it lets a test
	// leave a half-created container behind, as a failed cleanup does.
	onCreateErr func(name string, cfg docker.CreateConfig)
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

func (f *fakeDocker) Pull(_ context.Context, image, _ string) error {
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
	f.ctrs[id] = &fakeCtr{id: id, name: name, image: cfg.Image, network: cfg.HostConfig.NetworkMode, labels: cfg.Labels}
	return id, nil
}

func (f *fakeDocker) Start(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("start " + id)
	c := f.ctrs[id]
	if c == nil {
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	c.running = true
	f.seq++
	c.port = 40000 + f.seq
	return nil
}

func (f *fakeDocker) Stop(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("stop " + id)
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
	if f.ctrs[id] == nil {
		return &docker.Error{Reason: docker.ReasonNotFound}
	}
	delete(f.ctrs, id)
	return nil
}

func (f *fakeDocker) Inspect(_ context.Context, id string) (docker.ContainerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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
	return docker.ContainerInfo{ID: c.id, State: st, Running: c.running, ExitCode: c.exit, HostPort: c.port, ImageDigest: digest, Labels: c.labels}, nil
}

func (f *fakeDocker) ListLabelled(_ context.Context, label string) ([]docker.ContainerSummary, error) {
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

func (f *fakeDocker) Logs(context.Context, string, time.Time) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func (f *fakeDocker) Stats(context.Context, string) (docker.Stats, error) {
	return docker.Stats{}, nil
}

func (f *fakeDocker) RemoveImage(_ context.Context, ref string) error {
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
		h.r.Apply(docOf(wspec("o", "on_demand")))
		ch := h.ensureAsync("o")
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
	if len(fd.callsWith("create ")) != 0 {
		t.Fatal("started before the adoption sweep succeeded")
	}
	fd.mu.Lock()
	fd.listErr = nil
	fd.mu.Unlock()
	h.adv(adoptRetryInterval)
	h.waitState("a", StateRunning)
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
	var n int
	h.r.call(func() { n = len(h.r.ctrs) + len(h.r.timers) })
	if n != 2 { // only the idle scan and the monitor remain
		t.Fatalf("owner still holds %d containers+timers", n)
	}
}
