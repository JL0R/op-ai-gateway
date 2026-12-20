package wlrt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func mcpSpec(id string, maxInstances int) ContainerSpec {
	s := wspec(id, "on_demand")
	s.WorkloadType, s.Transport, s.PerUser, s.MaxInstances = "mcp", "http", true, maxInstances
	s.Env = map[string]string{"FIXED": "definition"}
	return s
}

func ikey(n int) string { return fmt.Sprintf("%024x", n) }

type instRes struct {
	addr    string
	release func()
	err     error
}

func (h *harness) ensureInstance(id, key string, env map[string]string) instRes {
	h.t.Helper()
	ch := make(chan instRes, 1)
	go func() {
		addr, rel, err := h.r.EnsureInstance(context.Background(), id, key, env)
		ch <- instRes{addr, rel, err}
	}()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		h.t.Fatal("EnsureInstance did not return")
		return instRes{}
	}
}

func (h *harness) mustInstance(id, key string, env map[string]string) instRes {
	h.t.Helper()
	r := h.ensureInstance(id, key, env)
	if r.err != nil {
		h.t.Fatalf("EnsureInstance(%s): %v", key, r.err)
	}
	return r
}

func (f *fakeDocker) byName(name string) *fakeCtr {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.ctrs {
		if c.name == name {
			cp := *c
			return &cp
		}
	}
	return nil
}

func TestEnsureInstanceNeedsEnvThenCreates(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(mcpSpec("m", 0)))
	k := ikey(1)

	if r := h.ensureInstance("m", k, nil); !errors.Is(r.err, ErrInstanceEnvRequired) {
		t.Fatalf("no env: %v, want ErrInstanceEnvRequired", r.err)
	}
	h.settled()
	if len(fd.callsWith("start ")) != 0 {
		t.Fatal("an instance was created without its environment")
	}

	r := h.mustInstance("m", k, map[string]string{"OP_USER_ID": "u1"})
	r.release()
	c := fd.byName("op-wl-m-u-" + k)
	if c == nil || !c.running {
		t.Fatalf("instance container not running: %+v", fd.running())
	}
	if c.labels["op.workload.container"] != "m-u-"+k || c.network != "op-wl-m-u-"+k {
		t.Errorf("labels %v network %q", c.labels, c.network)
	}
	if !strings.Contains(strings.Join(c.env, " "), "OP_USER_ID=u1") {
		t.Errorf("env %v lacks the header environment", c.env)
	}
	if got := fd.byName("op-wl-m"); got != nil {
		t.Error("the per_user definition itself ran a container")
	}
	// The definition is reached only through instances.
	if _, _, err := h.r.Ensure(context.Background(), "m"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Ensure on a per_user definition = %v, want ErrNotFound", err)
	}
	if h.r.Route("m").WorkloadType != "mcp" || h.r.Route("nope") != (RouteInfo{}) {
		t.Error("WorkloadType")
	}
}

func TestEnsureInstanceOnUnknownOrNonPerUser(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	plain := wspec("g", "on_demand")
	h.r.Apply(docOf(plain))
	for _, id := range []string{"g", "missing"} {
		if r := h.ensureInstance(id, ikey(1), map[string]string{}); !errors.Is(r.err, ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", id, r.err)
		}
	}
}

func TestExistingInstanceIgnoresEnvHeader(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(mcpSpec("m", 0)))
	k := ikey(1)
	first := h.mustInstance("m", k, map[string]string{"A": "one"})
	first.release()
	second := h.mustInstance("m", k, map[string]string{"A": "two"})
	second.release()
	third := h.mustInstance("m", k, nil) // no header at all: still served
	third.release()
	if second.addr != first.addr || third.addr != first.addr {
		t.Errorf("addresses differ: %q %q %q", first.addr, second.addr, third.addr)
	}
	if n := len(fd.callsWith("start ")); n != 1 {
		t.Fatalf("starts = %d, want 1", n)
	}
	if env := strings.Join(fd.byName("op-wl-m-u-"+k).env, " "); !strings.Contains(env, "A=one") || strings.Contains(env, "A=two") {
		t.Errorf("env %q changed by a later header", env)
	}
}

func TestInstanceLimitLRU(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(mcpSpec("m", 2)))
	env := map[string]string{}

	a := h.mustInstance("m", ikey(1), env)
	h.adv(time.Second)
	b := h.mustInstance("m", ikey(2), env)
	h.adv(time.Second)
	// Both in use: no idle instance, so the third user is refused.
	r := h.ensureInstance("m", ikey(3), env)
	var u ErrUnavailable
	if !errors.As(r.err, &u) || u.Reason != ReasonInstanceLimit {
		t.Fatalf("third with none idle: %v, want ErrUnavailable{instance_limit}", r.err)
	}
	// Release both; a was released first and so is the least recently used.
	a.release()
	h.adv(time.Second)
	b.release()
	h.adv(time.Second)
	// Eviction is asked for, not instant: the evicted instance still counts
	// until its container is gone, so the caller is told to retry.
	r = h.ensureInstance("m", ikey(3), env)
	if !errors.As(r.err, &u) || u.Reason != ReasonInstanceStopping {
		t.Fatalf("third at the limit with an idle instance: %v, want instance_stopping", r.err)
	}
	var c instRes
	h.waitFor("third created once the evicted instance is gone", func() bool {
		c = h.ensureInstance("m", ikey(3), env)
		return c.err == nil
	})
	c.release()
	h.waitFor("instance 1 stopped", func() bool { return fd.byName("op-wl-m-u-"+ikey(1)) == nil })
	if fd.byName("op-wl-m-u-"+ikey(2)) == nil || fd.byName("op-wl-m-u-"+ikey(3)) == nil {
		t.Errorf("the wrong instance was evicted; running %+v", fd.running())
	}
	// The evicted instance is gone: it needs its environment again.
	h.waitFor("evicted instance forgotten", func() bool {
		return errors.Is(h.ensureInstance("m", ikey(1), nil).err, ErrInstanceEnvRequired)
	})
}

func isLimit(err error) bool {
	var u ErrUnavailable
	return errors.As(err, &u) && u.Reason == ReasonInstanceLimit
}

func TestInstanceStartingIsNotEvictable(t *testing.T) {
	fd := newFakeDocker()
	fd.setHealthy(false)
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(mcpSpec("m", 1)))
	go func() {
		_, rel, _ := h.r.EnsureInstance(context.Background(), "m", ikey(1), map[string]string{})
		rel()
	}()
	h.waitFor("instance starting", func() bool { return len(fd.callsWith("start ")) == 1 })
	if r := h.ensureInstance("m", ikey(2), map[string]string{}); !isLimit(r.err) {
		t.Errorf("second user while the first starts: %v, want instance_limit", r.err)
	}
}

func TestRouterConcurrentInstanceCreateOnce(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(mcpSpec("m", 0)))
	k := ikey(7)
	var wg sync.WaitGroup
	res := make([]instRes, 10)
	for i := range res {
		wg.Add(1)
		go func() {
			defer wg.Done()
			addr, rel, err := h.r.EnsureInstance(context.Background(), "m", k, map[string]string{"A": fmt.Sprint(i)})
			res[i] = instRes{addr, rel, err}
		}()
	}
	wg.Wait()
	for i, r := range res {
		if r.err != nil {
			t.Fatalf("request %d: %v", i, r.err)
		}
		if r.addr != res[0].addr {
			t.Errorf("request %d got %q, want %q", i, r.addr, res[0].addr)
		}
		r.release()
	}
	if n := len(fd.callsWith("start ")); n != 1 {
		t.Errorf("starts = %d, want 1", n)
	}
}

func TestHeaderEnvCannotOverrideDefinitionEnv(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(mcpSpec("m", 0))) // env FIXED=definition, secret TOKEN=s3cr3t-value
	k := ikey(1)
	h.mustInstance("m", k, map[string]string{"FIXED": "evil", "TOKEN": "evil", "EXTRA": "x"}).release()
	env := strings.Join(fd.byName("op-wl-m-u-"+k).env, " ")
	if !strings.Contains(env, "FIXED=definition") || !strings.Contains(env, "TOKEN=s3cr3t-value") || !strings.Contains(env, "EXTRA=x") || strings.Contains(env, "evil") {
		t.Errorf("env %q", env)
	}
}

func TestInstanceIsOnDemandNeverPinnedAndVanishesWhenIdle(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := mcpSpec("m", 0)
	s.Mode, s.AdminState = "pinned", "force_running" // a per_user definition runs nothing itself
	h.r.Apply(docOf(s))
	h.settled()
	if len(fd.callsWith("start ")) != 0 {
		t.Fatal("a pinned per_user definition started a container")
	}
	k := ikey(1)
	h.mustInstance("m", k, map[string]string{}).release()
	for range 10 {
		h.adv(15 * time.Second)
	}
	h.waitFor("instance idled out", func() bool { return fd.byName("op-wl-m-u-"+k) == nil && !fd.hasNet("op-wl-m-u-"+k) })
	st, _ := h.status("m")
	if len(st.Instances) != 0 {
		t.Errorf("idle instance still listed: %+v", st.Instances)
	}
	if r := h.ensureInstance("m", k, nil); !errors.Is(r.err, ErrInstanceEnvRequired) {
		t.Errorf("after idling out: %v, want ErrInstanceEnvRequired", r.err)
	}
}

func TestInstancesFollowTheirDefinition(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := mcpSpec("m", 0)
	h.r.Apply(docOf(s))
	k := ikey(1)
	h.mustInstance("m", k, map[string]string{}).release()
	h.r.Apply(docOf(s)) // same document: the instance stays
	h.settled()
	if fd.byName("op-wl-m-u-"+k) == nil {
		t.Fatal("instance stopped by an unchanged document")
	}
	s.SpecHash = "h2"
	h.r.Apply(docOf(s))
	h.waitFor("instance removed on a spec change", func() bool { return fd.byName("op-wl-m-u-"+k) == nil })
	h.mustInstance("m", ikey(2), map[string]string{}).release()
	h.r.Apply(docOf()) // the definition is gone
	h.waitFor("instances removed with the definition", func() bool { return len(fd.running()) == 0 && !fd.hasNet("op-wl-m-u-"+ikey(2)) })
}

func TestStatusSampleListsInstances(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(mcpSpec("m", 0), wspec("g", "on_demand")))
	h.mustInstance("m", ikey(2), map[string]string{}).release()
	h.adv(time.Second)
	h.mustInstance("m", ikey(1), map[string]string{}).release()
	h.waitFor("two instances listed", func() bool {
		st, _ := h.status("m")
		return len(st.Instances) == 2
	})
	st, _ := h.status("m")
	if st.Instances[0].Key != ikey(1) || st.Instances[1].Key != ikey(2) {
		t.Errorf("instances not in key order: %+v", st.Instances)
	}
	for _, in := range st.Instances {
		if in.State != StateRunning || in.LastUsed.IsZero() {
			t.Errorf("instance %+v", in)
		}
	}
	if g, _ := h.status("g"); len(g.Instances) != 0 {
		t.Errorf("a plain container lists instances: %+v", g.Instances)
	}
	if len(h.r.Status()) != 2 {
		t.Errorf("instances must not be top-level entries: %+v", h.r.Status())
	}
	b, _ := json.Marshal(st)
	if !strings.Contains(string(b), `"instances":[{"key":"`+ikey(1)+`"`) {
		t.Errorf("json %s", b)
	}
}

func TestInstanceEnvIsMaskedInLogsAndNeverPrinted(t *testing.T) {
	fd := newFakeDocker()
	fd.logStream = io.NopCloser(strings.NewReader(string(muxFrame(1, "starting with key=hunter2-secret-value\n"))))
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(mcpSpec("m", 0)))
	k := ikey(1)
	h.mustInstance("m", k, map[string]string{"API_KEY": "hunter2-secret-value"}).release()
	h.r.call(func() {
		c := h.r.ctrs["m-u-"+k]
		for _, s := range []string{c.spec.String(), fmt.Sprintf("%#v", c.spec), fmt.Sprintf("%+v", c.spec)} {
			if strings.Contains(s, "hunter2-secret-value") {
				t.Errorf("spec printed the environment: %s", s)
			}
		}
	})
	b, _ := json.Marshal(h.r.Status())
	if strings.Contains(string(b), "hunter2-secret-value") {
		t.Errorf("status carries the environment: %s", b)
	}
	h.waitFor("log line recorded", func() bool { return strings.Contains(h.logText("m-u-"+k), "starting with key=") })
	if got := h.logText("m-u-" + k); strings.Contains(got, "hunter2-secret-value") {
		t.Errorf("log leaked the environment: %s", got)
	}
}

func TestInstancesCountAgainstAdmission(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, func(o *Options) { o.MaxContainers = 1 })
	m, g0 := mcpSpec("m", 0), wspec("g", "on_demand")
	m.IdleTimeoutSeconds, g0.StartupTimeoutSeconds = 10, 120
	h.r.Apply(docOf(m, g0))
	inst := h.mustInstance("m", ikey(1), map[string]string{})
	g := h.ensureAsync("g")
	h.settled()
	if st, _ := h.status("g"); st.State != StateStarting || st.Reason != ReasonAdmissionWait {
		t.Fatalf("g beside a running instance at MaxContainers=1: %+v", st)
	}
	inst.release()
	for range 4 {
		h.adv(5 * time.Second) // the instance idles out, freeing the slot
	}
	if res := recvEnsure(t, g); res.err != nil {
		t.Fatalf("g: %v", res.err)
	} else {
		res.release()
	}
}

// logText is the text the log hub retained for container id.
func (h *harness) logText(id string) string {
	hub := h.r.logs
	hub.mu.Lock()
	defer hub.mu.Unlock()
	l := hub.logs[id]
	if l == nil {
		return ""
	}
	var b strings.Builder
	for _, e := range l.ring.items() {
		b.WriteString(e.Text)
	}
	return b.String()
}

func TestForceStoppedDefinitionStopsItsInstances(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	s := mcpSpec("m", 0)
	h.r.Apply(docOf(s))
	k := ikey(1)
	h.mustInstance("m", k, map[string]string{}).release()
	if fd.byName("op-wl-m-u-"+k) == nil {
		t.Fatal("instance not running")
	}
	s.AdminState = "force_stopped" // not part of the spec hash: the instance is not recreated
	h.r.Apply(docOf(s))
	h.waitFor("instance stopped by force_stopped", func() bool { return fd.byName("op-wl-m-u-"+k) == nil })
	for _, key := range []string{k, ikey(2)} {
		r := h.ensureInstance("m", key, map[string]string{})
		var u ErrUnavailable
		if !errors.As(r.err, &u) || u.Reason != ReasonForceStopped {
			t.Errorf("instance %s on a force_stopped definition: %v, want force_stopped", key, r.err)
		}
	}
	if n := len(fd.callsWith("start ")); n != 1 {
		t.Errorf("starts = %d, want 1", n)
	}
}

func TestDocumentIdsShapedLikeInstancesAreIgnored(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(mcpSpec("m", 0)))
	k := ikey(1)
	h.mustInstance("m", k, map[string]string{}).release()
	h.r.Apply(docOf(mcpSpec("m", 0), wspec("m-u-"+k, "pinned")))
	h.settled()
	if _, ok := h.status("m-u-" + k); ok {
		t.Error("a document container took an instance's name")
	}
	if c := fd.byName("op-wl-m-u-" + k); c == nil || !c.running {
		t.Error("the instance was disturbed")
	}
}

// The instance environment never reaches the document cache: the source's
// cache file holds the document alone. The marker in a document secret shows
// the scan can see what is written there (plaintext, no key).
func TestInstanceEnvIsNotWrittenToTheDocumentCache(t *testing.T) {
	const envSecret, docSecret = "INSTANCE-ENV-SECRET-9", "DOC-SECRET-CONTROL-9"
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	cache := filepath.Join(t.TempDir(), "wl.cache.json")
	src := NewGatewaySource("http://127.0.0.1:1", "tok", nil, cache, nil)

	spec := mcpSpec("m", 0)
	spec.Secrets = map[string]string{"DOC": docSecret}
	doc := docOf(spec)
	doc.RouterToken = "rt"
	raw, _ := marshalDocument(doc)
	if _, _, err := src.ApplyPushed(raw); err != nil {
		t.Fatal(err)
	}
	h.r.Apply(doc)
	h.mustInstance("m", ikey(1), map[string]string{"API_KEY": envSecret}).release()
	doc.ETag = "e2" // a new document after the instance exists: persisted again
	raw, _ = marshalDocument(doc)
	if _, _, err := src.ApplyPushed(raw); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), docSecret) {
		t.Fatal("control failed: the cache scan cannot see a document secret")
	}
	if strings.Contains(string(b), envSecret) {
		t.Errorf("the instance environment reached the cache: %s", b)
	}
	if c := fd.byName("op-wl-m-u-" + ikey(1)); c == nil || !strings.Contains(strings.Join(c.env, " "), "API_KEY="+envSecret) {
		t.Error("the instance did not get its environment")
	}
}

// asyncInstance asks for an instance off the test goroutine.
func (h *harness) asyncInstance(id, key string, env map[string]string) chan instRes {
	ch := make(chan instRes, 1)
	go func() {
		addr, rel, err := h.r.EnsureInstance(context.Background(), id, key, env)
		ch <- instRes{addr, rel, err}
	}()
	return ch
}

// wantStoppingNow asserts that ch answers instance_stopping while the stop
// is still held (gate open): a waiter queued on the stopping instance would
// only be answered once the stop ends, with not_found.
func wantStoppingNow(t *testing.T, ch chan instRes, gate chan struct{}) {
	t.Helper()
	var r instRes
	select {
	case r = <-ch:
	case <-time.After(2 * time.Second):
		close(gate)
		r = <-ch
		t.Fatalf("request during the stop was queued, then answered %v; want instance_stopping at once", r.err)
	}
	var u ErrUnavailable
	if !errors.As(r.err, &u) || u.Reason != ReasonInstanceStopping {
		t.Fatalf("request during the stop: %v, want instance_stopping", r.err)
	}
}

func TestInstanceBeingStoppedAnswersInstanceStopping(t *testing.T) {
	env := map[string]string{"KEY": "v"}
	t.Run("idle stop", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, nil)
		h.r.Apply(docOf(mcpSpec("m", 0)))
		k := ikey(1)
		h.mustInstance("m", k, env).release()
		gate := make(chan struct{})
		fd.mu.Lock()
		fd.stopGate = gate
		fd.mu.Unlock()
		for range 10 {
			h.adv(15 * time.Second)
		}
		h.waitFor("idle stop under way", func() bool { return len(fd.callsWith("stop ")) > 0 })
		wantStoppingNow(t, h.asyncInstance("m", k, env), gate)
		close(gate)
		h.waitFor("instance gone", func() bool { return fd.byName("op-wl-m-u-"+k) == nil })
		h.mustInstance("m", k, env).release() // the gateway's retry recreates it
	})
	t.Run("crash stop", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, nil)
		h.r.Apply(docOf(mcpSpec("m", 0)))
		k := ikey(1)
		rel := h.mustInstance("m", k, env).release
		gate := make(chan struct{})
		fd.mu.Lock()
		fd.stopGate = gate
		fd.mu.Unlock()
		fd.crash(fd.byName("op-wl-m-u-"+k).id, 1)
		h.adv(5 * time.Second)
		h.waitFor("crash stop under way", func() bool { return len(fd.callsWith("stop ")) > 0 })
		wantStoppingNow(t, h.asyncInstance("m", k, env), gate)
		rel()
		close(gate)
	})
	t.Run("spec change with a waiter", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, nil)
		s := mcpSpec("m", 0)
		h.r.Apply(docOf(s))
		gate := make(chan struct{})
		fd.mu.Lock()
		fd.startGate = gate
		fd.mu.Unlock()
		ch := h.asyncInstance("m", ikey(1), env)
		h.waitFor("instance starting", func() bool { return fd.byName("op-wl-m-u-"+ikey(1)) != nil })
		s.SpecHash = "h2"
		h.r.Apply(docOf(s))
		wantStoppingNow(t, ch, gate)
		close(gate)
	})
}

// agentSpec is an agent definition as the gateway sends it: only the
// workload type says it is a stdio, per-instance container.
func agentSpec(id string, maxInstances int) ContainerSpec {
	s := wspec(id, modeOnDemand)
	s.Port, s.HealthPath = nil, ""
	s.WorkloadType, s.MaxInstances = WorkloadTypeAgent, maxInstances
	return s
}

func TestAgentWorkloadTypeBuildsStdioInstance(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(agentSpec("ag", 3)))
	if info := h.r.Route("ag"); info.WorkloadType != WorkloadTypeAgent || info.Transport != TransportStdio || !info.PerUser {
		t.Fatalf("route %+v", info)
	}
	// The create config of an instance is the stdio one: open stdin, log
	// driver none, no port.
	var inst ContainerSpec
	h.r.call(func() { inst = instanceSpec(h.r.ctrs["ag"].spec, ikey(1), nil) })
	cfg := BuildCreateConfig(inst, "op-wl-ag", 0)
	if !cfg.OpenStdin || cfg.HostConfig.LogConfig == nil || cfg.HostConfig.LogConfig.Type != "none" || len(cfg.ExposedPorts) != 0 {
		t.Fatalf("config %+v", cfg)
	}
	// A request needs no port: the instance starts from the key alone.
	h.mustInstance("ag", ikey(1), map[string]string{"OP_SESSION_ID": "s1"}).release()
	h.waitFor("instance running", func() bool { return fd.byName("op-wl-ag-u-"+ikey(1)) != nil })
	if _, err := parseDocument([]byte(`{"containers":[{"id":"ag","workload_type":"agent"}]}`)); err != nil {
		t.Fatal(err)
	}
	doc, _ := parseDocument([]byte(`{"containers":[{"id":"ag","workload_type":"agent"}]}`))
	if c := doc.Containers[0]; c.Transport != TransportStdio || !c.PerUser {
		t.Fatalf("parsed spec %+v", c)
	}
}

func TestInstanceStatusCarriesCPU(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(agentSpec("ag", 0)))
	h.mustInstance("ag", ikey(1), map[string]string{}).release()
	fd.setStats(docker.Stats{CPUTotalNanos: 7_000, MemoryBytes: 3 << 20})
	h.adv(statsInterval)
	h.waitFor("instance reading", func() bool {
		st, _ := h.status("ag")
		return len(st.Instances) == 1 && st.Instances[0].CPUNanos == 7_000 && st.Instances[0].MemoryBytes == 3<<20
	})
	b, _ := json.Marshal(h.r.Status()[0].Instances[0])
	if !strings.Contains(string(b), `"cpu_nanos":7000`) || !strings.Contains(string(b), `"memory_bytes":3145728`) {
		t.Fatalf("json %s", b)
	}
}

func TestStopInstanceRemovesAndClosesRelay(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(agentSpec("ag", 0)))
	host := stdioRouter(t, h)
	key := ikey(1)
	env := map[string]string{HeaderInstanceEnv: encodeEnv(t, map[string]string{"OP_SESSION_ID": "s1"})}
	c := mustRelay(t, host, "/c/ag/u/"+key+"/stdio", env)
	c.roundTrip(t, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	if err := h.r.StopInstance(context.Background(), "ag", key); err != nil {
		t.Fatal(err)
	}
	c.ended(t)
	if h.has(InstanceID("ag", key)) {
		t.Fatal("instance still held after StopInstance returned")
	}
	if got := fd.callsWith("stop "); len(got) == 0 {
		t.Fatalf("no stop recorded: %v", fd.allCalls())
	}
	if got := fd.callsWith("remove "); len(got) == 0 {
		t.Fatalf("no remove recorded: %v", fd.allCalls())
	}
	if err := h.r.StopInstance(context.Background(), "ag", key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second stop: %v", err)
	}
}
