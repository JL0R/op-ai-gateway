// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"op-ai-server-agent/internal/wlrt/docker"
	"op-ai-server-agent/internal/wlrt/vm"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeVMAPI is a vm.Backend over a fake Docker: its instances are the
// fake's containers (so the whole runtime lifecycle runs on it), every
// error is a *vm.Error as the real backend's are, and the calls the adapter
// makes that have no Docker counterpart are recorded in the same call log
// ("prepare", "sweep", "closeall").
type fakeVMAPI struct {
	fd *fakeDocker

	mu          sync.Mutex
	specs       []vm.InstanceSpec
	ports       map[string]int // by instance id: the spec's port
	prepareErr  error          // Prepare fails with it
	createErr   error          // the next Create fails with it
	preparingMB int
	leftovers   []string      // runtime ids Sweep finds
	sweepGate   chan struct{} // when set, Sweep waits for it (or ctx)
	sweepErr    error         // Sweep fails with it
	graceful    map[string]bool
	closeCtx    []time.Time // the deadline of every CloseAll's ctx
	usable      string
	gcGate      chan struct{} // when set, GCImages waits for it (or ctx)
}

func newFakeVMAPI() *fakeVMAPI {
	return &fakeVMAPI{fd: newFakeDocker(), ports: map[string]int{}}
}

// asVMErr turns the fake Docker's errors into the vm backend's.
func asVMErr(err error) error {
	if r := docker.ReasonOf(err); r != "" {
		return &vm.Error{Reason: r}
	}
	return err
}

func (f *fakeVMAPI) record(s string) {
	f.fd.mu.Lock()
	f.fd.record(s)
	f.fd.mu.Unlock()
}

func (f *fakeVMAPI) Prepare(ctx context.Context, image, auth string) error {
	f.mu.Lock()
	err := f.prepareErr
	f.mu.Unlock()
	f.record("prepare " + image)
	if err != nil {
		return err
	}
	return asVMErr(f.fd.Pull(ctx, image, auth))
}

func (f *fakeVMAPI) Create(ctx context.Context, s vm.InstanceSpec) (string, error) {
	f.mu.Lock()
	f.specs = append(f.specs, s)
	err := f.createErr
	f.createErr = nil
	f.mu.Unlock()
	if err != nil {
		return "", err
	}
	name := docker.NetworkPrefix + s.RuntimeID
	f.fd.mu.Lock()
	f.fd.nets[name] = true // a VM has no Docker network: the fake needs one
	f.fd.mu.Unlock()
	id, err := f.fd.Create(ctx, name, docker.CreateConfig{Image: s.Image, Env: s.Env, Labels: s.Labels, HostConfig: docker.HostConfig{NetworkMode: name}})
	if err != nil {
		return "", asVMErr(err)
	}
	f.mu.Lock()
	f.ports[id] = s.Port
	f.mu.Unlock()
	return id, nil
}

func (f *fakeVMAPI) lastSpec() vm.InstanceSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.specs) == 0 {
		return vm.InstanceSpec{}
	}
	return f.specs[len(f.specs)-1]
}

func (f *fakeVMAPI) Start(ctx context.Context, id string) error { return asVMErr(f.fd.Start(ctx, id)) }

func (f *fakeVMAPI) Stop(ctx context.Context, id string, grace time.Duration) error {
	return asVMErr(f.fd.Stop(ctx, id, grace))
}

func (f *fakeVMAPI) Kill(ctx context.Context, id string) error { return asVMErr(f.fd.Kill(ctx, id)) }

func (f *fakeVMAPI) Remove(ctx context.Context, id string) error {
	return asVMErr(f.fd.Remove(ctx, id))
}

func (f *fakeVMAPI) Inspect(ctx context.Context, id string) (vm.Info, error) {
	i, err := f.fd.Inspect(ctx, id)
	if err != nil {
		return vm.Info{}, asVMErr(err)
	}
	f.mu.Lock()
	port := f.ports[id]
	f.mu.Unlock()
	return vm.Info{ID: i.ID, State: i.State, Running: i.Running, ExitCode: i.ExitCode, Port: port, ImageDigest: i.ImageDigest, Labels: i.Labels, User: i.User}, nil
}

func (f *fakeVMAPI) List(context.Context) ([]vm.Info, error) {
	f.fd.mu.Lock()
	defer f.fd.mu.Unlock()
	f.fd.record("list-vms")
	var out []vm.Info
	for _, c := range f.fd.ctrs {
		st := "exited"
		if c.running {
			st = "running"
		}
		out = append(out, vm.Info{ID: c.id, State: st, Running: c.running, Labels: c.labels})
	}
	slices.SortFunc(out, func(a, b vm.Info) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (f *fakeVMAPI) Logs(ctx context.Context, id string, since time.Time, stdout bool) (io.ReadCloser, error) {
	rc, err := f.fd.Logs(ctx, id, since, stdout)
	return rc, asVMErr(err)
}

func (f *fakeVMAPI) Attach(ctx context.Context, id string) (io.WriteCloser, io.Reader, func() error, error) {
	a, err := f.fd.Attach(ctx, id)
	if err != nil {
		return nil, nil, nil, asVMErr(err)
	}
	return a.Stdin, a.Stdout, a.Close, nil
}

func (f *fakeVMAPI) AttachStderr(ctx context.Context, id string) (io.ReadCloser, error) {
	rc, err := f.fd.AttachStderr(ctx, id)
	return rc, asVMErr(err)
}

func (f *fakeVMAPI) Restart(ctx context.Context, id string, grace time.Duration) error {
	return asVMErr(f.fd.Restart(ctx, id, grace))
}

func (f *fakeVMAPI) Stats(ctx context.Context, id string) (vm.Stats, error) {
	st, err := f.fd.Stats(ctx, id)
	return vm.Stats{CPUNanos: st.CPUTotalNanos, MemoryBytes: st.MemoryBytes}, asVMErr(err)
}

func (f *fakeVMAPI) RemoveImage(ctx context.Context, ref string) error {
	return asVMErr(f.fd.RemoveImage(ctx, ref))
}

// GCImages records "gc <kept refs, sorted>" and waits for gcGate when set.
func (f *fakeVMAPI) GCImages(ctx context.Context, keep []string) error {
	f.mu.Lock()
	gate := f.gcGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	k := append([]string(nil), keep...)
	sort.Strings(k)
	f.record("gc " + strings.Join(k, ","))
	return nil
}

func (f *fakeVMAPI) Pause(ctx context.Context, id string) error { return asVMErr(f.fd.Pause(ctx, id)) }

func (f *fakeVMAPI) Unpause(ctx context.Context, id string) error {
	return asVMErr(f.fd.Unpause(ctx, id))
}

func (f *fakeVMAPI) Exec(ctx context.Context, id string, cmd []string) (string, int, error) {
	execID, code, err := f.fd.Exec(ctx, id, cmd)
	return execID, code, asVMErr(err)
}

func (f *fakeVMAPI) ExecRunning(ctx context.Context, execID string) (bool, error) {
	running, err := f.fd.ExecRunning(ctx, execID)
	return running, asVMErr(err)
}

func (f *fakeVMAPI) Dial(context.Context, string) (net.Conn, error) {
	client, server := net.Pipe()
	_ = server.Close()
	return client, nil
}

func (f *fakeVMAPI) Usable() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.usable
}

func (f *fakeVMAPI) PreparingMB() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.preparingMB
}

func (f *fakeVMAPI) Sweep(ctx context.Context, graceful func(runtimeID string) bool) error {
	f.mu.Lock()
	gate := f.sweepGate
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
	f.graceful = map[string]bool{}
	for _, rid := range f.leftovers {
		f.graceful[rid] = graceful(rid)
	}
	f.record("sweep")
	return f.sweepErr
}

func (f *fakeVMAPI) CloseAll(ctx context.Context) {
	dl, _ := ctx.Deadline()
	f.mu.Lock()
	f.closeCtx = append(f.closeCtx, dl)
	f.mu.Unlock()
	f.record("closeall")
}

// vmHarness is a harness whose runtime has the adapter over a fakeVMAPI as
// its vm backend, next to the Docker fake fd.
func vmHarness(t *testing.T, fd *fakeDocker, mut func(*Options)) (*harness, *fakeVMAPI) {
	t.Helper()
	api := newFakeVMAPI()
	h := newHarness(t, fd, func(o *Options) {
		o.VM, o.VMOverheadMB = &vmBackend{b: api}, 96
		if mut != nil {
			mut(o)
		}
	})
	return h, api
}

// callsOf returns the calls in log that start with one of prefixes.
func callsOf(log []string, prefixes ...string) []string {
	var out []string
	for _, c := range log {
		for _, p := range prefixes {
			if strings.HasPrefix(c, p) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func TestVMBackendCreateMapsConfig(t *testing.T) {
	api := newFakeVMAPI()
	api.fd.images[testImage] = true
	be := &vmBackend{b: api}
	spec := wspec("a", modePinned)
	cpu := 1500
	spec.CPUMillis = &cpu
	spec.Args = []string{"serve", "--port", "8080"}
	spec.Env = map[string]string{"MODE": "test"}
	mounts := []docker.Mount{{Type: docker.MountTypeBind, Source: "/srv/areas/a/x/work", Target: "/me", ReadOnly: true}}
	cfg := BuildCreateConfig(spec, docker.NetworkPrefix+"a", 0, mounts)
	if _, err := be.Create(context.Background(), docker.NetworkPrefix+"a", cfg); err != nil {
		t.Fatal(err)
	}
	got := api.lastSpec()
	want := vm.InstanceSpec{
		RuntimeID: "a", Image: testImage, SpecHash: spec.SpecHash,
		Args: []string{"serve", "--port", "8080"}, Env: []string{"MODE=test", "TOKEN=s3cr3t-value"},
		MemoryMB: 256, VCPUs: 2, Port: 8080,
		Mounts: []vm.Mount{{Source: "/srv/areas/a/x/work", Target: "/me", ReadOnly: true}},
		Labels: map[string]string{"op.workload": "1", "op.workload.container": "a", "op.workload.spec": spec.SpecHash},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("instance spec\n got %+v\nwant %+v", got, want)
	}

	// A stdio entry exposes no port and opens stdin.
	cfg = BuildCreateConfig(stdioSpec("s"), docker.NetworkPrefix+"s", 0, nil)
	if _, err := be.Create(context.Background(), docker.NetworkPrefix+"s", cfg); err != nil {
		t.Fatal(err)
	}
	if got := api.lastSpec(); !got.Stdio || got.Port != 0 || got.VCPUs != 1 {
		t.Fatalf("stdio spec %+v, want stdio, port 0, 1 vCPU", got)
	}

	// A mount that is not a bind mount is refused, never dropped.
	cfg = BuildCreateConfig(spec, docker.NetworkPrefix+"a", 0, []docker.Mount{{Type: "volume", Source: "v", Target: "/v"}})
	n := len(api.specs)
	if _, err := be.Create(context.Background(), docker.NetworkPrefix+"a", cfg); docker.ReasonOf(err) != vm.ReasonStartFailed {
		t.Fatalf("non-bind mount: %v, want start_failed", err)
	}
	if len(api.specs) != n {
		t.Fatal("a config with a non-bind mount reached the vm backend")
	}
}

// A vm entry without a memory limit never reaches qemu as -m 0: the
// adapter refuses it (start_failed) and the vm backend is never asked.
func TestVMBackendRefusesZeroMemory(t *testing.T) {
	api := newFakeVMAPI()
	be := &vmBackend{b: api}
	spec := wspec("a", modePinned)
	spec.MemoryMB = 0
	cfg := BuildCreateConfig(spec, docker.NetworkPrefix+"a", 0, nil)
	if _, err := be.Create(context.Background(), docker.NetworkPrefix+"a", cfg); docker.ReasonOf(err) != vm.ReasonStartFailed {
		t.Fatalf("Create with memory 0: %v, want start_failed", err)
	}
	if len(api.specs) != 0 {
		t.Fatalf("the vm backend was asked: %+v", api.specs)
	}

	// Through the runtime: the entry fails with start_failed and no VM
	// is created.
	h, api := vmHarness(t, newFakeDocker(), nil)
	api.fd.images[testImage] = true
	s := vmSpec("a", modePinned)
	s.MemoryMB = 0
	h.r.Apply(docOf(s))
	st := h.waitState("a", StateBackoff)
	if st.Reason != vm.ReasonStartFailed {
		t.Fatalf("reason = %q, want start_failed", st.Reason)
	}
	if got := api.fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("VM created: %v", got)
	}
}

func TestVMBackendInspectFillsHostPort(t *testing.T) {
	api := newFakeVMAPI()
	api.fd.images[testImage] = true
	be := &vmBackend{b: api}
	cfg := BuildCreateConfig(wspec("a", modePinned), docker.NetworkPrefix+"a", 0, nil)
	id, err := be.Create(context.Background(), docker.NetworkPrefix+"a", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := be.Start(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	info, err := be.Inspect(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if info.HostPort != 8080 || !info.Running || info.ID != id {
		t.Fatalf("inspect %+v, want running with HostPort 8080", info)
	}

	// Through the runtime: the entry is reached at <id>.vsock:8080.
	h, api := vmHarness(t, newFakeDocker(), nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmSpec("a", modeOnDemand)))
	res := recvEnsure(t, h.ensureAsync("a"))
	if res.err != nil {
		t.Fatal(res.err)
	}
	defer res.release()
	var dockerID, addr string
	h.r.call(func() { c := h.r.ctrs["a"]; dockerID, addr = c.dockerID, h.r.addrOf(c) })
	if want := dockerID + ".vsock:8080"; addr != want || res.addr != want {
		t.Fatalf("addr %q / Ensure %q, want %q", addr, res.addr, want)
	}
}

func TestVMBackendListLabelledFilters(t *testing.T) {
	api := newFakeVMAPI()
	api.fd.seed(&fakeCtr{id: "vm-a", image: testImage, running: true, labels: map[string]string{"op.workload": "1", "op.workload.container": "a"}})
	api.fd.seed(&fakeCtr{id: "vm-b", image: testImage, labels: map[string]string{"op.workload": "1", "op.workload.container": "b"}})
	api.fd.seed(&fakeCtr{id: "vm-left", image: testImage}) // a leftover: no labels
	be := &vmBackend{b: api}
	got, err := be.ListLabelled(context.Background(), "op.workload.container=a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "vm-a" || !slices.Equal(got[0].Names, []string{"/vm-a"}) || got[0].State != "running" || got[0].Labels["op.workload.container"] != "a" {
		t.Fatalf("container=a lists %+v", got)
	}
	got, err = be.ListLabelled(context.Background(), "op.workload=1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "vm-a" || got[1].ID != "vm-b" {
		t.Fatalf("op.workload=1 lists %+v, want vm-a and vm-b", got)
	}
}

func TestVMBackendLogsFlagPassThrough(t *testing.T) {
	api := newFakeVMAPI()
	be := &vmBackend{b: api}
	for _, stdout := range []bool{false, true} {
		rc, err := be.Logs(context.Background(), "vm-a", time.Time{}, stdout)
		if err != nil {
			t.Fatal(err)
		}
		_ = rc.Close()
	}
	if got := api.fd.logFlags(); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("vm Logs stdout flags %v, want [false true]", got)
	}
}

func TestVMBackendAttachStderrBeforeStart(t *testing.T) {
	h, api := vmHarness(t, newFakeDocker(), nil)
	api.fd.images[testImage] = true
	streams := api.fd.queueStderr(1)
	s := stdioSpec("a")
	s.Isolation, s.Mode = IsolationVM, modePinned
	h.r.Apply(docOf(s))
	st := h.waitState("a", StateRunning)
	order := callsOf(api.fd.allCalls(), "attach-stderr ", "start ")
	if len(order) < 2 || order[0] != "attach-stderr "+st.DockerID || order[1] != "start "+st.DockerID {
		t.Fatalf("vm calls %v, want the stderr attach before the start", order)
	}
	streams[0].write(t, muxFrame(2, "guest warning\n"))
	h.waitFor("stderr in the log hub", func() bool { return h.retained("a", "guest warning") })
}

func TestVMBackendLogsDemux(t *testing.T) {
	h, api := vmHarness(t, newFakeDocker(), nil)
	api.fd.images[testImage] = true
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	api.fd.logStream = pr
	h.r.Apply(docOf(vmSpec("a", modePinned)))
	h.waitState("a", StateRunning)
	h.watch(`{"container_ids":["a"],"epochs":{"a":1}}`)
	h.drainAll()
	_, _ = pw.Write(muxFrame(1, "token=s3cr3t-value out\n"))
	_, _ = pw.Write(muxFrame(2, "err done\n"))
	got := h.waitText("err done")
	if strings.Contains(got, "s3cr3t") || !strings.Contains(got, "token=${secret:TOKEN} out") {
		t.Fatalf("live text %q, want the demuxed lines with the secret masked", got)
	}
}

func TestVMBackendErrorsKeepReason(t *testing.T) {
	// Every reason of the vm backend survives as the *docker.Error reason;
	// errors without one become a fixed code, never their text.
	be := &vmBackend{b: newFakeVMAPI()}
	for _, reason := range []string{
		vm.ReasonNotFound, vm.ReasonExited, vm.ReasonStartTimeout, vm.ReasonGuestMismatch,
		vm.ReasonRootfsPrepareFailed, vm.ReasonImagePullFailed, vm.ReasonImageDigestRequired,
		vm.ReasonStartFailed, vm.ReasonNotRunning, vm.ReasonExecFailed, vm.ReasonDialFailed,
		vm.ReasonAttachBusy, vm.ReasonQMPFailed, vm.ReasonStatsUnavailable,
		vm.ReasonImageInUse, vm.ReasonImageRemoveFailed,
	} {
		err := vmErr(fmt.Errorf("wrapped: %w", &vm.Error{Reason: reason}), "fallback")
		if docker.ReasonOf(err) != reason || reasonOf(err) != reason || !reasonCodeRe.MatchString(reason) {
			t.Errorf("vm reason %s became %v", reason, err)
		}
	}
	pathErr := &os.PathError{Op: "remove", Path: "/var/lib/op-ai-server-agent/vm/run/vm-1", Err: errors.New("busy")}
	for _, c := range []struct {
		name string
		call func(api *fakeVMAPI) error
		want string
	}{
		{"create", func(api *fakeVMAPI) error {
			api.createErr = pathErr
			_, err := be.Create(context.Background(), "op-wl-a", BuildCreateConfig(wspec("a", modePinned), "op-wl-a", 0, nil))
			return err
		}, vm.ReasonStartFailed},
		{"pull", func(api *fakeVMAPI) error {
			api.prepareErr = pathErr
			return be.Pull(context.Background(), testImage, "")
		}, vm.ReasonRootfsPrepareFailed},
		{"pull guest mismatch", func(api *fakeVMAPI) error {
			api.prepareErr = &vm.Error{Reason: vm.ReasonGuestMismatch}
			return be.Pull(context.Background(), testImage, "")
		}, vm.ReasonGuestMismatch},
		{"remove", func(api *fakeVMAPI) error {
			api.fd.removeErr = pathErr
			api.fd.seed(&fakeCtr{id: "x", image: testImage})
			return be.Remove(context.Background(), "x")
		}, vm.ReasonStartFailed},
	} {
		api := newFakeVMAPI()
		be.b = api
		err := c.call(api)
		if docker.ReasonOf(err) != c.want || strings.Contains(err.Error(), "/var/lib") {
			t.Errorf("%s: %v, want reason %s without the path", c.name, err, c.want)
		}
	}
	// A context's end stays itself: an exec past its bound is told from a
	// failure by it.
	if err := vmErr(fmt.Errorf("at /x: %w", context.DeadlineExceeded), "fallback"); err != context.DeadlineExceeded {
		t.Errorf("deadline became %v", err)
	}
	if err := vmErr(context.Canceled, "fallback"); err != context.Canceled {
		t.Errorf("cancel became %v", err)
	}
	// A reason of an unexpected shape is never passed on.
	if err := vmErr(&vm.Error{Reason: "/etc/passwd"}, "fallback"); docker.ReasonOf(err) != "fallback" {
		t.Errorf("malformed reason became %v", err)
	}
	// not_found is the runtime's not_found (lifecycle pulls on it).
	if _, err := be.Inspect(context.Background(), "nope"); docker.ReasonOf(err) != docker.ReasonNotFound {
		t.Errorf("unknown instance: %v, want not_found", err)
	}

	// Through the runtime: a failed preparation is start_failed with the
	// vm reason.
	h, api := vmHarness(t, newFakeDocker(), nil)
	api.prepareErr = &vm.Error{Reason: vm.ReasonRootfsPrepareFailed}
	h.r.Apply(docOf(vmSpec("a", modeOnDemand)))
	res := recvEnsure(t, h.ensureAsync("a"))
	if !errors.Is(res.err, ErrStartTimeout) {
		t.Fatalf("Ensure = %v, want ErrStartTimeout", res.err)
	}
	h.waitState("a", StateBackoff)
	h.adv(backoffCap)
	if st := h.waitState("a", StateStartFailed); st.Reason != vm.ReasonRootfsPrepareFailed {
		t.Fatalf("reason = %q, want rootfs_prepare_failed", st.Reason)
	}
}

func TestMaybeRemoveImagePerBackend(t *testing.T) {
	fd := newFakeDocker()
	h, api := vmHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("c", modePinned), vmSpec("v", modePinned)))
	h.waitState("c", StateRunning)
	h.waitState("v", StateRunning)
	if len(fd.callsWith("pull ")) != 1 || len(api.fd.callsWith("prepare ")) != 1 {
		t.Fatalf("pulls: Docker %v, vm %v", fd.callsWith("pull "), api.fd.callsWith("prepare "))
	}

	h.r.Apply(docOf(wspec("c", modePinned)))
	h.waitFor("vm image removed", func() bool { return len(api.fd.callsWith("rmi ")) == 1 })
	h.settled()
	if got := fd.callsWith("rmi "); len(got) != 0 {
		t.Fatalf("Docker removed the image a container entry runs: %v", got)
	}

	h.r.Apply(docOf())
	h.waitFor("Docker image removed", func() bool { return len(fd.callsWith("rmi ")) == 1 })
	h.settled()
	if got := api.fd.callsWith("rmi "); len(got) != 1 {
		t.Fatalf("vm removals %v, want exactly one", got)
	}
}

// A removal decided before a start of the same image on the same backend
// is waited for by that start: it never takes the image between the
// start's preparation and its create.
func TestImageRemovalWaitedForByNextStart(t *testing.T) {
	h, api := vmHarness(t, newFakeDocker(), nil)
	h.r.Apply(docOf(vmSpec("a", modePinned)))
	h.waitState("a", StateRunning)
	gate := make(chan struct{})
	removing := make(chan struct{}, 1)
	api.fd.mu.Lock()
	api.fd.onRemoveImage = func() { removing <- struct{}{}; <-gate }
	api.fd.mu.Unlock()
	h.r.Apply(docOf())
	select {
	case <-removing:
	case <-time.After(5 * time.Second):
		t.Fatal("the image was not removed")
	}
	// The image is wanted again while its removal is still in flight.
	h.r.Apply(docOf(vmSpec("b", modePinned)))
	h.settled()
	if got := api.fd.callsWith("create op-wl-b"); len(got) != 0 {
		t.Fatalf("a start went on while the removal of its image ran: %v", got)
	}
	close(gate)
	h.waitState("b", StateRunning)
	log := api.fd.allCalls()
	if i, j := slices.Index(log, "rmi "+testImage), slices.Index(log, "create op-wl-b"); i < 0 || j < i {
		t.Fatalf("calls %v, want the removal before the next create", log)
	}
}

func TestAdmitCountsVMOverhead(t *testing.T) {
	h, _ := vmHarness(t, newFakeDocker(), func(o *Options) {
		o.AvailableMemoryMB, o.MemoryReserveMB = func() int { return 1000 }, 0
	})
	vmc := &ctr{id: "v", spec: vmSpec("v", modePinned)}
	vmc.spec.MemoryMB = 950
	box := &ctr{id: "c", spec: wspec("c", modePinned)}
	box.spec.MemoryMB = 950
	var vmOK, boxOK, heldVM bool
	h.r.call(func() {
		vmOK, boxOK = h.r.admit(vmc), h.r.admit(box)
		// A VM held by another entry needs its overhead too: 850 + 96 for
		// the candidate and 96 for the held one exceed 1000 (the held
		// one's limit is in the live reading).
		run := &ctr{id: "r", spec: vmSpec("r", modePinned), dockerID: "vm-1", be: h.r.vmBackend(), state: StateRunning}
		h.r.ctrs["r"] = run
		box.spec.MemoryMB = 850
		vmc.spec.MemoryMB = 850
		heldVM = h.r.admit(vmc)
		if !h.r.admit(box) { // 850 + 96 (the held VM) fits
			heldVM = true
		}
		delete(h.r.ctrs, "r")
	})
	if vmOK {
		t.Error("vm 950 admitted: 950 + 96 > 1000")
	}
	if !boxOK {
		t.Error("container 950 refused")
	}
	if heldVM {
		t.Error("a held VM's overhead was not counted")
	}
}

func TestAdmitCountsPreparingVM(t *testing.T) {
	h, api := vmHarness(t, newFakeDocker(), func(o *Options) {
		o.AvailableMemoryMB, o.MemoryReserveMB = func() int { return 1000 }, 0
	})
	box := &ctr{id: "c", spec: wspec("c", modePinned)}
	box.spec.MemoryMB = 600
	var before, during bool
	h.r.call(func() { before = h.r.admit(box) })
	api.mu.Lock()
	api.preparingMB = 512
	api.mu.Unlock()
	h.r.call(func() { during = h.r.admit(box) })
	if !before || during {
		t.Fatalf("admitted %v without and %v with a 512 MB preparation, want true/false", before, during)
	}
}

func TestCloseStopsVMsGracefully(t *testing.T) {
	fd := newFakeDocker()
	api := newFakeVMAPI()
	h, dir := areaHarness(t, fd, func(o *Options) { o.VM = &vmBackend{b: api} })
	spec := agentSpec("ag", 0)
	spec.Isolation = IsolationVM
	h.r.Apply(docOf(spec, wspec("box", modePinned)))
	h.waitState("box", StateRunning)
	srv := newAreaServer(t, api.fd)
	startWithWork(t, h, dir, ikey(1), srv)
	before := len(fd.allCalls())
	start := time.Now()
	h.r.Close()
	if got := order(api.fd.allCalls()); got != "stop,push" {
		t.Fatalf("vm order at shutdown %s, want stop,push", got)
	}
	log := api.fd.allCalls()
	if i, j := slices.Index(log, "push"), slices.Index(log, "closeall"); j < i {
		t.Fatalf("CloseAll before the final push: %v", log)
	}
	if len(api.closeCtx) != 1 {
		t.Fatalf("CloseAll called %d times, want once", len(api.closeCtx))
	}
	if vmCloseTimeout != 24*time.Second {
		t.Fatalf("vmCloseTimeout = %v, want 24s", vmCloseTimeout)
	}
	if dl := api.closeCtx[0]; dl.Before(start.Add(vmCloseTimeout)) || dl.After(time.Now().Add(vmCloseTimeout)) {
		t.Fatalf("CloseAll deadline %v, want Close time + %v", dl, vmCloseTimeout)
	}
	if got := callsOf(fd.allCalls()[before:], "stop ", "kill ", "remove "); len(got) != 0 {
		t.Fatalf("Close touched Docker containers: %v", got)
	}
}

func TestAdoptionSweepsVMNeverAdopts(t *testing.T) {
	fd := newFakeDocker()
	api := newFakeVMAPI()
	api.leftovers = []string{"vol", InstanceID("vol", ikey(1)), "plain"}
	// A running VM labelled like a current entry with its spec hash: the
	// vm backend never adopts it.
	spec := vmSpec("plain", modePinned)
	api.fd.seed(&fakeCtr{id: "vm-old", image: testImage, running: true, labels: map[string]string{"op.workload": "1", "op.workload.container": "plain", "op.workload.spec": spec.SpecHash}})
	h := newHarness(t, fd, func(o *Options) { o.VM = &vmBackend{b: api} })
	vol := vmSpec("vol", modeOnDemand)
	vol.Volumes = []VolumeSpec{{}} // never started here: only its graceful sweep matters
	h.r.Apply(docOf(spec, vol))
	h.waitState("plain", StateRunning)
	api.mu.Lock()
	got := api.graceful
	api.mu.Unlock()
	want := map[string]bool{"vol": true, InstanceID("vol", ikey(1)): true, "plain": false}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Sweep graceful %v, want %v", got, want)
	}
	var dockerID string
	h.r.call(func() { dockerID = h.r.ctrs["plain"].dockerID })
	if dockerID == "vm-old" {
		t.Fatal("a leftover VM was adopted")
	}
	if len(api.fd.callsWith("sweep")) != 1 {
		t.Fatalf("vm sweeps %v, want one", api.fd.callsWith("sweep"))
	}
}

// Docker unreachable at startup: the Docker adoption keeps failing, and a
// vm entry starts all the same (its own startup phase is done); a
// container entry waits for Docker.
func TestVMEntryStartsWhileDockerUnreachable(t *testing.T) {
	fd := newFakeDocker()
	fd.listErr = &docker.Error{Reason: docker.ReasonUnreachable}
	h, api := vmHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmSpec("v", modeOnDemand), wspec("c", modePinned)))
	h.waitFor("c stopped/docker_not_usable", func() bool {
		st, ok := h.status("c")
		return ok && st.State == StateStopped && st.Reason == ReasonDockerNotUsable
	})
	res := recvEnsure(t, h.ensureAsync("v"))
	if res.err != nil {
		t.Fatalf("vm Ensure while Docker is unreachable: %v", res.err)
	}
	res.release()
	h.waitState("v", StateRunning)
	h.adv(adoptRetryInterval) // a Docker retry fails again: the VM keeps running
	h.settled()
	if st, _ := h.status("v"); st.State != StateRunning {
		t.Fatalf("vm entry %+v after a failed Docker retry", st)
	}
	if got := fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("Docker created %v", got)
	}
}

func TestPrepTimeoutBelowPullExtension(t *testing.T) {
	if vm.PrepTimeout+3*time.Minute > maxPullExtension {
		t.Fatalf("vm.PrepTimeout %v + 3m exceeds maxPullExtension %v: a preparation could outlive the waiter's pull credit", vm.PrepTimeout, maxPullExtension)
	}
}
