// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"op-ai-server-agent/internal/wlrt/docker"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeVM is a vm backend over a fake Docker: its instances are the fake's
// containers, reached at "<id>.vsock:<port>" through Dial (which records the
// address and hands out one end of an in-memory pipe).
type fakeVM struct {
	*fakeDocker
	usable string // Usable answer

	dialMu sync.Mutex
	dialed []string
}

func newFakeVM() *fakeVM { return &fakeVM{fakeDocker: newFakeDocker()} }

func (*fakeVM) Kind() string { return IsolationVM }

func (*fakeVM) Addr(id string, port int) string {
	return id + vsockHostSuffix + ":" + strconv.Itoa(port)
}

func (v *fakeVM) Dial(_ context.Context, addr string) (net.Conn, error) {
	v.dialMu.Lock()
	v.dialed = append(v.dialed, addr)
	v.dialMu.Unlock()
	client, server := net.Pipe()
	_ = server.Close()
	return client, nil
}

func (v *fakeVM) dials() []string {
	v.dialMu.Lock()
	defer v.dialMu.Unlock()
	return append([]string(nil), v.dialed...)
}

func (*fakeVM) Adopts() bool { return false }

func (v *fakeVM) Usable() string { return v.usable }

// vmSpec is wspec with isolation vm.
func vmSpec(id, mode string) ContainerSpec {
	s := wspec(id, mode)
	s.Isolation = IsolationVM
	return s
}

func TestRuntimeDialRoutesVsockAddrs(t *testing.T) {
	vm := newFakeVM()
	r := New(Options{GOOS: "linux", VM: vm})
	t.Cleanup(r.Close)
	conn, err := r.dial(context.Background(), "tcp", "vm-1.vsock:80")
	if err != nil {
		t.Fatalf("vsock dial: %v", err)
	}
	_ = conn.Close()
	if got := vm.dials(); len(got) != 1 || got[0] != "vm-1.vsock:80" {
		t.Fatalf("vm backend dialled %v, want [vm-1.vsock:80]", got)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err == nil {
			_ = c.Close()
			close(accepted)
		}
	}()
	conn, err = r.dial(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("tcp dial: %v", err)
	}
	_ = conn.Close()
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener saw no connection")
	}
	if got := vm.dials(); len(got) != 1 {
		t.Fatalf("a tcp address reached the vm backend: %v", got)
	}
}

// noCreates fails when fd created or started anything.
func noCreates(t *testing.T, what string, fd *fakeDocker) {
	t.Helper()
	if got := append(fd.callsWith("create "), fd.callsWith("start ")...); len(got) != 0 {
		t.Fatalf("%s created or started: %v", what, got)
	}
}

func TestBlockVMRequiredByLocalKey(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, func(o *Options) { o.RequireVM = true })
	h.r.Apply(docOf(wspec("a", "on_demand")))
	st := h.waitState("a", StateNotPermitted)
	if st.Reason != ReasonVMRequired {
		t.Fatalf("reason = %q, want %q", st.Reason, ReasonVMRequired)
	}
	res := recvEnsure(t, h.ensureAsync("a"))
	if !errors.Is(res.err, ErrUnavailable{Reason: ReasonNotPermitted}) {
		t.Fatalf("Ensure = %v, want not_permitted", res.err)
	}
	h.settled()
	noCreates(t, "Docker", fd)
}

func TestBlockVMRequiredByDocumentPolicy(t *testing.T) {
	fd := newFakeDocker()
	vm := newFakeVM()
	h := newHarness(t, fd, func(o *Options) { o.VM = vm })
	doc := docOf(wspec("a", "pinned"))
	doc.IsolationPolicy = IsolationVM
	h.r.Apply(doc)
	st := h.waitState("a", StateNotPermitted)
	if st.Reason != ReasonVMRequired {
		t.Fatalf("reason = %q, want %q", st.Reason, ReasonVMRequired)
	}
	h.settled()
	noCreates(t, "Docker", fd)
	noCreates(t, "the vm backend", vm.fakeDocker)
}

// An isolation policy the agent does not know fails closed: it is read as vm, so
// a container entry is refused (never run with a weaker isolation) and a vm entry
// still runs.
func TestUnknownDocumentPolicyCountsAsVM(t *testing.T) {
	fd := newFakeDocker()
	vm := newFakeVM()
	h := newHarness(t, fd, func(o *Options) { o.VM = vm })
	doc := docOf(wspec("a", "pinned"), vmSpec("b", "pinned"))
	doc.IsolationPolicy = "microvm"
	h.r.Apply(doc)
	st := h.waitState("a", StateNotPermitted)
	if st.Reason != ReasonVMRequired {
		t.Fatalf("reason = %q, want %q", st.Reason, ReasonVMRequired)
	}
	h.waitState("b", StateRunning)
	h.settled()
	noCreates(t, "Docker", fd)
}

func TestRequireVMAllowsVMEntry(t *testing.T) {
	fd := newFakeDocker()
	vm := newFakeVM()
	h := newHarness(t, fd, func(o *Options) { o.RequireVM, o.VM = true, vm })
	h.r.Apply(docOf(vmSpec("a", "pinned")))
	h.waitState("a", StateRunning)
	if got := vm.callsWith("start "); len(got) != 1 {
		t.Fatalf("vm starts = %v, want one", got)
	}
	noCreates(t, "Docker", fd)
}

func TestBlockVMNotEnabledWithoutBackend(t *testing.T) {
	fd := newFakeDocker()
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(vmSpec("a", "pinned")))
	st := h.waitState("a", StateNotPermitted)
	if st.Reason != ReasonVMNotEnabled {
		t.Fatalf("reason = %q, want %q", st.Reason, ReasonVMNotEnabled)
	}
	res := recvEnsure(t, h.ensureAsync("a"))
	if !errors.Is(res.err, ErrUnavailable{Reason: ReasonNotPermitted}) {
		t.Fatalf("Ensure = %v, want not_permitted", res.err)
	}
	h.settled()
	noCreates(t, "Docker", fd)
}

func TestBlockVMUnusableReason(t *testing.T) {
	fd := newFakeDocker()
	vm := newFakeVM()
	vm.usable = "guest_mismatch"
	h := newHarness(t, fd, func(o *Options) { o.VM = vm })
	h.r.Apply(docOf(vmSpec("a", "on_demand")))
	h.waitFor("a stopped/guest_mismatch", func() bool {
		st, ok := h.status("a")
		return ok && st.State == StateStopped && st.Reason == "guest_mismatch"
	})
	res := recvEnsure(t, h.ensureAsync("a"))
	if !errors.Is(res.err, ErrUnavailable{Reason: ReasonNotPermitted}) {
		t.Fatalf("Ensure = %v, want not_permitted", res.err)
	}
	h.settled()
	noCreates(t, "the vm backend", vm.fakeDocker)
}

func TestVMEntryUsesVMBackend(t *testing.T) {
	fd := newFakeDocker()
	vm := newFakeVM()
	h := newHarness(t, fd, func(o *Options) { o.VM = vm })
	h.r.Apply(docOf(vmSpec("a", "on_demand")))
	res := recvEnsure(t, h.ensureAsync("a"))
	if res.err != nil {
		t.Fatalf("Ensure: %v", res.err)
	}
	defer res.release()
	run := vm.running()
	if len(run) != 1 {
		t.Fatalf("vm instances running = %d, want 1", len(run))
	}
	if want := run[0].id + ".vsock:" + strconv.Itoa(run[0].port); res.addr != want {
		t.Fatalf("Ensure addr = %q, want %q", res.addr, want)
	}
	if got := vm.callsWith("start "); len(got) != 1 {
		t.Fatalf("vm starts = %v, want one", got)
	}
	noCreates(t, "Docker", fd)
}

// A vm entry starts on a runtime without any Docker client (workload
// allow_qemu only): the adoption phase does not wait for a Docker sweep.
func TestVMEntryStartsWithoutDocker(t *testing.T) {
	vm := newFakeVM()
	h := newHarness(t, newFakeDocker(), func(o *Options) { o.Docker, o.VM = nil, vm })
	h.r.Apply(docOf(vmSpec("a", "pinned"), wspec("b", "pinned")))
	h.waitState("a", StateRunning)
	if st := h.waitState("b", StateStopped); st.Reason != ReasonDockerNotUsable {
		t.Fatalf("container entry reason = %q, want %q", st.Reason, ReasonDockerNotUsable)
	}
}

func TestStatusEchoesIsolation(t *testing.T) {
	fd := newFakeDocker()
	vm := newFakeVM()
	h := newHarness(t, fd, func(o *Options) { o.VM = vm })
	h.r.Apply(docOf(vmSpec("v", "pinned"), wspec("c", "pinned")))
	h.waitState("v", StateRunning)
	h.waitState("c", StateRunning)
	v, _ := h.status("v")
	c, _ := h.status("c")
	if v.Isolation != IsolationVM || c.Isolation != "" {
		t.Fatalf("isolation = %q / %q, want vm / empty", v.Isolation, c.Isolation)
	}
	vj, _ := json.Marshal(v)
	cj, _ := json.Marshal(c)
	if !strings.Contains(string(vj), `"isolation":"vm"`) {
		t.Errorf("vm status JSON %s lacks isolation vm", vj)
	}
	if strings.Contains(string(cj), `"isolation"`) {
		t.Errorf("container status JSON %s carries isolation", cj)
	}
}

// The adoption sweep is the Docker backend's: a Docker container labelled
// for a vm entry is stale (removed), never adopted as that entry.
func TestAdoptionNeverAdoptsDockerForVMEntry(t *testing.T) {
	fd := newFakeDocker()
	fd.images[testImage] = true
	spec := vmSpec("a", "pinned")
	labels := map[string]string{"op.workload": "1", "op.workload.container": "a", "op.workload.spec": spec.SpecHash}
	fd.seed(&fakeCtr{id: "old", name: "op-wl-a", image: testImage, network: "op-wl-a", running: true, port: 41000, labels: labels})
	vm := newFakeVM()
	h := newHarness(t, fd, func(o *Options) { o.VM = vm })
	h.r.Apply(docOf(spec))
	h.waitState("a", StateRunning)
	h.waitFor("stale Docker container removed", func() bool { return !fd.has("old") })
	if got := vm.callsWith("start "); len(got) != 1 {
		t.Fatalf("vm starts = %v, want one", got)
	}
}

// A leftover of a failed cleanup is swept on the backend that made it, before
// a start on another backend. An entry whose isolation switched from
// container to vm first tries to clear its Docker leftover; without volumes a
// failing sweep there does not hold the vm start back (a vm entry never fails
// on Docker): the leftover stays recorded and is swept on Docker once it
// removes again.
func TestLeftoverSweptOnItsOwnBackend(t *testing.T) {
	fd := newFakeDocker()
	fd.images[testImage] = true
	fd.createErr = &docker.Error{Reason: docker.ReasonLimitsUnsupported, CleanupFailed: true}
	fd.onCreateErr = func(name string, cfg docker.CreateConfig) {
		fd.ctrs["half"] = &fakeCtr{id: "half", name: name + "-half", image: cfg.Image, network: cfg.HostConfig.NetworkMode, labels: cfg.Labels}
	}
	fd.removeErr = &docker.Error{Reason: docker.ReasonDaemonError}
	vm := newFakeVM()
	h := newHarness(t, fd, func(o *Options) { o.VM = vm })
	h.r.Apply(docOf(wspec("a", "pinned")))
	h.waitState("a", StateBackoff)
	h.settled()
	if !fd.has("half") {
		t.Fatal("the half-created container is gone although every remove failed")
	}

	// The isolation switches while the Docker leftover cannot be removed:
	// the VM starts all the same.
	spec := vmSpec("a", "pinned")
	spec.SpecHash = "h2-a"
	h.r.Apply(docOf(spec))
	h.adv(backoffCap)
	h.waitState("a", StateRunning)
	if !fd.has("half") {
		t.Fatal("the Docker leftover is gone although every remove failed")
	}
	if got := vm.callsWith("start "); len(got) != 1 {
		t.Fatalf("vm starts = %v, want one", got)
	}

	// Docker removes again: the leftover's own retry sweeps it there.
	fd.mu.Lock()
	fd.removeErr = nil
	fd.mu.Unlock()
	h.adv(adoptRetryInterval)
	h.waitFor("the Docker leftover swept", func() bool { return !fd.has("half") })
	if st, _ := h.status("a"); st.State != StateRunning {
		t.Fatalf("vm entry %+v after the leftover sweep", st)
	}
}

// With volumes, the Docker leftover holds the vm start back until it is
// swept: it might be a container still writing the same volume.
func TestLeftoverWithVolumesHoldsVMStart(t *testing.T) {
	fd := newFakeDocker()
	fd.images[testImage] = true
	fd.createErr = &docker.Error{Reason: docker.ReasonLimitsUnsupported, CleanupFailed: true}
	fd.onCreateErr = func(name string, cfg docker.CreateConfig) {
		fd.ctrs["half"] = &fakeCtr{id: "half", name: name + "-half", image: cfg.Image, network: cfg.HostConfig.NetworkMode, labels: cfg.Labels}
	}
	fd.removeErr = &docker.Error{Reason: docker.ReasonDaemonError}
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(volumeSpec(vl.srv, false)))
	h.waitState("vc", StateBackoff)
	h.settled()
	if !fd.has("half") {
		t.Fatal("the half-created container is gone although every remove failed")
	}

	spec := vmVolumeSpec(vl)
	spec.SpecHash = "h2-vc"
	h.r.Apply(docOf(spec))
	h.adv(backoffCap)
	h.waitState("vc", StateBackoff)
	h.settled()
	if got := api.fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("vm started while the Docker leftover remained: %v", got)
	}

	fd.mu.Lock()
	fd.removeErr = nil
	fd.mu.Unlock()
	h.adv(backoffCap)
	h.waitState("vc", StateRunning)
	if fd.has("half") {
		t.Fatal("the Docker leftover was never swept")
	}
}

// TestVMImagesCollectedAtStartupAndAfterRemoval pins that the vm backend's
// images of no current definition are collected -- once the startup sweep
// is done (images an earlier agent prepared included) and again when a
// definition leaves the document -- and that a VM start waits for a
// collection in flight.
func TestVMImagesCollectedAtStartupAndAfterRemoval(t *testing.T) {
	h, api := vmHarness(t, newFakeDocker(), nil)
	api.fd.images[testImage] = true
	other := "ghcr.io/acme/other" + testDigest
	api.fd.images[other] = true
	b := vmSpec("b", modePinned)
	b.Image = other
	h.r.Apply(docOf(vmSpec("a", modePinned), b, wspec("ctr", modeOnDemand)))
	h.waitState("a", StateRunning)
	h.waitFor("the startup collection", func() bool { return len(api.fd.callsWith("gc ")) == 1 })
	want := "gc " + strings.Join(sortedStrings(testImage, other), ",")
	if got := api.fd.callsWith("gc "); got[0] != want {
		t.Fatalf("startup collection %q, want %q (the vm entries' images only)", got[0], want)
	}

	gate := make(chan struct{})
	api.mu.Lock()
	api.gcGate = gate
	api.mu.Unlock()
	h.r.Apply(docOf(vmSpec("a", modePinned), wspec("ctr", modeOnDemand)))
	h.waitFor("the collection after b left", func() bool {
		var running bool
		h.r.call(func() { running = h.r.vmGC != nil })
		return running
	})
	// A new vm entry waits for the collection in flight before it starts.
	c := vmSpec("c", modePinned)
	c.Image = other
	h.r.Apply(docOf(vmSpec("a", modePinned), c, wspec("ctr", modeOnDemand)))
	h.settled()
	if got := api.fd.callsWith("create op-wl-c"); len(got) != 0 {
		t.Fatalf("a VM was created during the image collection: %v", got)
	}
	close(gate)
	h.waitState("c", StateRunning)
	got := api.fd.callsWith("gc ")
	if len(got) < 2 || got[1] != "gc "+testImage {
		t.Fatalf("collections %v, want one keeping only a's image after b left", got)
	}
}

func sortedStrings(s ...string) []string {
	sort.Strings(s)
	return s
}
