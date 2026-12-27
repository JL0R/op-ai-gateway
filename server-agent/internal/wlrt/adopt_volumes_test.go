// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bytes"
	"log/slog"
	"op-ai-server-agent/internal/wlrt/docker"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncLog is a slog destination a test reads while the runtime writes.
type syncLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) count(level, msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range strings.Split(l.b.String(), "\n") {
		if strings.Contains(line, "level="+level) && strings.Contains(line, msg) {
			n++
		}
	}
	return n
}

// captureSlog sends the default logger to a syncLog at debug level for the
// test.
func captureSlog(t *testing.T) *syncLog {
	t.Helper()
	var l syncLog
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&l, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &l
}

const stuckMsg = "could be neither stopped nor killed"

// vmVolumeHarness is vmHarness with an areas directory and a volume
// listener whose pushes are recorded in the vm fake's call log.
func vmVolumeHarness(t *testing.T, fd *fakeDocker, mut func(*Options)) (*harness, *fakeVMAPI, *volumeListener) {
	t.Helper()
	dir := t.TempDir()
	h, api := vmHarness(t, fd, func(o *Options) {
		o.AreasDir, o.AreaGrace = dir, time.Hour
		if mut != nil {
			mut(o)
		}
	})
	return h, api, newVolumeListener(t, api.fd)
}

// vmVolumeSpec is the volume test entry "vc" with isolation vm.
func vmVolumeSpec(vl *volumeListener) ContainerSpec {
	s := volumeSpec(vl.srv, false)
	s.Isolation = IsolationVM
	return s
}

// waitReason waits until entry id is in state with reason.
func (h *harness) waitReason(id, state, reason string) {
	h.t.Helper()
	h.waitFor(id+" "+state+"/"+reason, func() bool {
		st, ok := h.status(id)
		return ok && st.State == state && st.Reason == reason
	})
}

// (a) A vm entry without volumes does not wait for a Docker adoption that
// is still running.
func TestVMEntryStartsDuringSlowDockerAdoption(t *testing.T) {
	fd := newFakeDocker()
	gate := make(chan struct{})
	fd.listGate = gate
	h, api := vmHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmSpec("v", modeOnDemand)))
	res := recvEnsure(t, h.ensureAsync("v"))
	if res.err != nil {
		t.Fatalf("vm Ensure during the Docker adoption: %v", res.err)
	}
	res.release()
	if got := fd.callsWith("list op.workload=1"); len(got) != 0 {
		t.Fatalf("the Docker adoption finished before the gate opened: %v", got)
	}
	close(gate)
}

// (b) A vm entry with volumes starts only once the Docker adoption -- which
// may still be stopping a stale container of the same definition on the
// same volume -- has succeeded.
func TestVMVolumeEntryWaitsForDockerAdoption(t *testing.T) {
	fd := newFakeDocker()
	gate := make(chan struct{})
	fd.listGate = gate
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmVolumeSpec(vl)))
	h.settled()
	if got := api.fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("the VM was created while the Docker adoption ran: %v", got)
	}
	// Not even its volume is staged (pulling) while the adoption runs.
	if st, _ := h.status("vc"); st.State != StateStopped {
		t.Fatalf("vm entry with volumes %+v during the Docker adoption, want stopped", st)
	}
	close(gate)
	h.waitState("vc", StateRunning)
}

// (c) A Docker adoption that failed against a live daemon is not settled:
// the vm entry with volumes stays blocked (docker_not_usable) until a later
// attempt succeeds; a vm entry without volumes runs meanwhile.
func TestVMVolumeEntryBlockedByFailedDockerAdoption(t *testing.T) {
	fd := newFakeDocker()
	fd.listErr = &docker.Error{Reason: docker.ReasonDaemonError}
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmVolumeSpec(vl), vmSpec("plain", modePinned)))
	h.waitReason("vc", StateStopped, ReasonDockerNotUsable)
	h.waitState("plain", StateRunning)
	res := recvEnsure(t, h.ensureAsync("vc"))
	if res.err != (ErrUnavailable{Reason: ReasonDockerNotUsable}) {
		t.Fatalf("Ensure of the blocked entry = %v, want docker_not_usable", res.err)
	}
	if got := api.fd.callsWith("create op-wl-vc"); len(got) != 0 {
		t.Fatalf("the VM with volumes was created: %v", got)
	}
	fd.mu.Lock()
	fd.listErr = nil
	fd.mu.Unlock()
	h.adv(adoptRetryInterval)
	h.waitState("vc", StateRunning)
}

// (d) Without Docker there is nothing to wait for: a vm entry with volumes
// starts once the vm sweep is done.
func TestVMVolumeEntryStartsWithoutDocker(t *testing.T) {
	h, api, vl := vmVolumeHarness(t, newFakeDocker(), func(o *Options) { o.Docker = nil })
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmVolumeSpec(vl)))
	h.waitState("vc", StateRunning)
}

// The rule is symmetric: a container entry with volumes waits for the vm
// sweep, and a failed sweep is not settled until a retry succeeds.
func TestContainerVolumeEntryWaitsForVMSweep(t *testing.T) {
	fd := newFakeDocker()
	gate := make(chan struct{})
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.mu.Lock()
	api.sweepGate = gate
	api.sweepErr = &docker.Error{Reason: docker.ReasonDaemonError} // any failure
	api.mu.Unlock()
	h.r.Apply(docOf(volumeSpec(vl.srv, false), wspec("plain", modePinned)))
	h.waitState("plain", StateRunning) // no volumes: no wait on the vm sweep
	h.settled()
	if got := fd.callsWith("create op-wl-vc"); len(got) != 0 {
		t.Fatalf("the container with volumes was created during the vm sweep: %v", got)
	}
	close(gate)
	h.waitFor("the failed vm sweep", func() bool { return len(api.fd.callsWith("sweep")) == 1 })
	h.settled()
	if got := fd.callsWith("create op-wl-vc"); len(got) != 0 {
		t.Fatalf("the container with volumes was created after a failed vm sweep: %v", got)
	}
	api.mu.Lock()
	api.sweepErr = nil
	api.mu.Unlock()
	h.adv(adoptRetryInterval)
	h.waitState("vc", StateRunning)
}

// A Docker adoption that hangs past adoptAttemptTimeout holds the vm entries
// with volumes as failed (docker_not_usable) until it ends with success; it
// is no Docker failure, so a container entry keeps waiting for the adoption
// and its Ensure is answered once the adoption is done.
func TestDockerAdoptionTimeoutHoldsOnlyVMVolumeEntries(t *testing.T) {
	fd := newFakeDocker()
	gate := make(chan struct{})
	fd.listGate = gate
	fd.images[testImage] = true
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmVolumeSpec(vl), wspec("box", modeOnDemand)))
	h.settled()
	h.adv(adoptAttemptTimeout)
	h.waitReason("vc", StateStopped, ReasonDockerNotUsable)
	if got := api.fd.callsWith("create op-wl-vc"); len(got) != 0 {
		t.Fatalf("the VM with volumes was created after the timeout: %v", got)
	}
	var dockerErr string
	h.r.call(func() { dockerErr = h.r.dockerErr })
	if dockerErr != "" {
		t.Fatalf("a slow adoption failed Docker (%q)", dockerErr)
	}
	if st, _ := h.status("box"); st.Reason == ReasonDockerNotUsable {
		t.Fatalf("container entry %+v after a slow adoption, want it waiting", st)
	}
	box := h.ensureAsync("box")
	h.settled()
	close(gate)
	if res := recvEnsure(t, box); res.err != nil {
		t.Fatalf("Ensure of a container entry across a slow adoption: %v", res.err)
	} else {
		res.release()
	}
	h.waitState("vc", StateRunning)
}

// On a Docker-only host a slow adoption never turns container entries into
// docker_not_usable: they wait for it as before VM isolation existed.
func TestSlowDockerAdoptionSparesDockerOnlyHost(t *testing.T) {
	fd := newFakeDocker()
	gate := make(chan struct{})
	fd.listGate = gate
	fd.images[testImage] = true
	h := newHarness(t, fd, nil)
	h.r.Apply(docOf(wspec("pin", modePinned), wspec("box", modeOnDemand)))
	h.settled()
	box := h.ensureAsync("box")
	h.adv(adoptAttemptTimeout + time.Minute)
	h.settled()
	for _, id := range []string{"pin", "box"} {
		if st, _ := h.status(id); st.Reason == ReasonDockerNotUsable {
			t.Fatalf("%s = %+v after a slow adoption on a Docker-only host", id, st)
		}
	}
	select {
	case res := <-box:
		t.Fatalf("Ensure answered during the adoption: %+v", res)
	default:
	}
	close(gate)
	if res := recvEnsure(t, box); res.err != nil {
		t.Fatalf("Ensure after the slow adoption: %v", res.err)
	} else {
		res.release()
	}
	h.waitState("pin", StateRunning)
}

// A stale container of a definition with volumes that can be neither
// stopped nor killed may still write the volume: Docker stays unsettled for
// the vm entries with volumes, which stay blocked (docker_not_usable) while
// the 5 s retry tries again. It is no failed adoption: container entries
// start as usual. Once the container is gone, the vm entry starts.
func TestUnstoppableStaleVolumeContainerHoldsVMVolumeEntry(t *testing.T) {
	fd := newFakeDocker()
	fd.images[testImage] = true
	fd.seed(&fakeCtr{
		id: "old-run", name: "op-wl-vc", image: testImage, network: "op-wl-vc", running: true,
		labels: map[string]string{"op.workload": "1", "op.workload.container": "vc", "op.workload.spec": "old-hash"},
	})
	fd.stopErr = &docker.Error{Reason: docker.ReasonDaemonError}
	fd.killErr = &docker.Error{Reason: docker.ReasonDaemonError}
	logs := captureSlog(t)
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmVolumeSpec(vl), wspec("plain", modePinned)))
	h.waitFor("the failed stop and kill", func() bool { return len(fd.callsWith("kill old-run")) == 1 })
	h.waitReason("vc", StateStopped, ReasonDockerNotUsable)
	h.waitState("plain", StateRunning)
	var dockerErr string
	h.r.call(func() { dockerErr = h.r.dockerErr })
	if dockerErr != "" {
		t.Fatalf("a stuck stale container failed the Docker adoption (%q)", dockerErr)
	}
	res := recvEnsure(t, h.ensureAsync("vc"))
	if res.err != (ErrUnavailable{Reason: ReasonDockerNotUsable}) {
		t.Fatalf("Ensure while the stale container may still write: %v, want docker_not_usable", res.err)
	}
	if got := api.fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("the VM was created while the stale container may still write: %v", got)
	}
	h.adv(adoptRetryInterval) // a retry that fails again keeps the hold
	h.waitFor("the second kill", func() bool { return len(fd.callsWith("kill old-run")) == 2 })
	h.settled()
	h.waitReason("vc", StateStopped, ReasonDockerNotUsable)
	h.adv(adoptRetryInterval)
	h.waitFor("the third kill", func() bool { return len(fd.callsWith("kill old-run")) == 3 })
	h.settled()
	// One warning names the container; the retries log at debug level.
	if n := logs.count("WARN", stuckMsg); n != 1 {
		t.Fatalf("%d warnings for one stuck container over three attempts, want 1", n)
	}
	if n := logs.count("DEBUG", stuckMsg); n != 2 {
		t.Fatalf("%d debug lines for the two retries, want 2", n)
	}
	fd.mu.Lock()
	fd.stopErr, fd.killErr = nil, nil
	fd.mu.Unlock()
	h.adv(adoptRetryInterval)
	h.waitState("vc", StateRunning)
	if fd.has("old-run") {
		t.Fatal("the stale container was not removed by the retry")
	}
}

// On a Docker-only host a stuck stale container with volumes holds nothing
// back: container entries with and without volumes start as before. A
// container started for an entry with volumes is labelled so, and a stale
// one with that label is stopped with grace even when no current entry
// names its id.
func TestUnstoppableStaleContainerSparesDockerEntries(t *testing.T) {
	fd := newFakeDocker()
	fd.images[testImage] = true
	fd.seed(&fakeCtr{
		id: "gone-run", name: "op-wl-gone", image: testImage, network: "op-wl-gone", running: true,
		labels: map[string]string{"op.workload": "1", "op.workload.container": "gone-u-" + ikey(1), "op.workload.spec": "h", labelVolumes: "1"},
	})
	fd.stopErr = &docker.Error{Reason: docker.ReasonDaemonError}
	fd.killErr = &docker.Error{Reason: docker.ReasonDaemonError}
	dir := t.TempDir()
	vl := newVolumeListener(t, fd)
	logs := captureSlog(t)
	h := newHarness(t, fd, func(o *Options) { o.AreasDir, o.AreaGrace = dir, time.Hour })
	h.r.Apply(docOf(volumeSpec(vl.srv, false), wspec("plain", modePinned)))
	h.waitFor("the graceful stop of the stale container", func() bool { return len(fd.callsWith("kill gone-run")) == 1 })
	st := h.waitState("vc", StateRunning) // the stale container is still stuck
	ps := h.waitState("plain", StateRunning)
	if got := fd.callsWith("stop gone-run"); len(got) == 0 {
		t.Fatalf("the labelled stale container was not stopped with grace: %v", fd.allCalls())
	}
	if res := recvEnsure(t, h.ensureAsync("plain")); res.err != nil {
		t.Fatalf("Ensure of a container entry: %v", res.err)
	} else {
		res.release()
	}
	fd.mu.Lock()
	vcLabels, plainLabels := fd.ctrs[st.DockerID].labels, fd.ctrs[ps.DockerID].labels
	fd.mu.Unlock()
	if vcLabels[labelVolumes] != "1" {
		t.Fatalf("labels of a container with volumes: %v", vcLabels)
	}
	if plainLabels[labelVolumes] != "" {
		t.Fatalf("a container without volumes is labelled as having volumes: %v", plainLabels)
	}
	// Nothing waits for it here: no retry loop. The operator still learns
	// once that it may be writing its volumes, without the vm-entry note.
	h.adv(adoptRetryInterval)
	h.settled()
	if got := fd.callsWith("kill gone-run"); len(got) != 1 {
		t.Fatalf("kill calls %v on a Docker-only host, want the one of the adoption", got)
	}
	if n := logs.count("WARN", stuckMsg); n != 1 {
		t.Fatalf("%d stuck-container warnings on a Docker-only host, want 1", n)
	}
	if n := logs.count("DEBUG", stuckMsg) + logs.count("WARN", "vm entries"); n != 0 {
		t.Fatalf("%d retry or vm-entry log lines on a Docker-only host, want none", n)
	}
}

// A vm sweep that keeps failing blocks the entries with volumes on either
// backend with a reason (vm_not_usable), and their waiters are answered;
// entries without volumes run. A successful retry lifts it.
func TestFailingVMSweepBlocksVolumeEntriesWithReason(t *testing.T) {
	fd := newFakeDocker()
	fd.images[testImage] = true
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.fd.images[testImage] = true
	api.mu.Lock()
	api.sweepErr = &docker.Error{Reason: docker.ReasonDaemonError}
	api.mu.Unlock()
	h.r.Apply(docOf(volumeSpec(vl.srv, false), wspec("plain", modePinned)))
	h.waitState("plain", StateRunning)
	h.waitReason("vc", StateStopped, ReasonVMNotUsable)
	res := recvEnsure(t, h.ensureAsync("vc"))
	if res.err != (ErrUnavailable{Reason: ReasonVMNotUsable}) {
		t.Fatalf("Ensure while the vm sweep fails: %v, want vm_not_usable", res.err)
	}
	h.adv(adoptRetryInterval) // a retry that fails again keeps the reason
	h.waitFor("the second vm sweep", func() bool { return len(api.fd.callsWith("sweep")) == 2 })
	h.settled()
	h.waitReason("vc", StateStopped, ReasonVMNotUsable)
	api.mu.Lock()
	api.sweepErr = nil
	api.mu.Unlock()
	h.adv(adoptRetryInterval)
	h.waitState("vc", StateRunning)
}

// One predicate (hasVolumes) decides what is never adopted and what is
// stopped with grace: a per-user instance with volume areas, of a
// definition without volumes, is stopped with grace like a definition with
// volumes, and never adopted.
func TestAdoptionSetsUseTheVolumePredicate(t *testing.T) {
	h := newHarness(t, newFakeDocker(), nil)
	def := wspec("tpl", modeOnDemand)
	h.r.Apply(docOf(def))
	iid, other := InstanceID("tpl", ikey(1)), InstanceID("tpl", ikey(2))
	var (
		want     map[string]string
		graceful map[string]bool
	)
	h.r.call(func() {
		h.r.ctrs[iid] = &ctr{
			id: iid, parent: "tpl", spec: def, state: StateStopped, since: h.r.clk.Now(),
			areaSpecs: []InstanceArea{{AreaID: "a1", Kind: AreaKindVolume}},
		}
		h.r.ctrs[other] = &ctr{id: other, parent: "tpl", spec: def, state: StateStopped, since: h.r.clk.Now()}
		want, graceful = h.r.adoptionSets()
		delete(h.r.ctrs, iid)
		delete(h.r.ctrs, other)
	})
	if !isGraceful(graceful, iid) {
		t.Errorf("an instance with volume areas is not stopped with grace: %v", graceful)
	}
	if _, ok := want[iid]; ok {
		t.Errorf("an instance with volume areas would be adopted: %v", want)
	}
	if isGraceful(graceful, "tpl") || isGraceful(graceful, other) {
		t.Errorf("entries without volumes stopped with grace: %v", graceful)
	}
	if _, ok := want[other]; !ok {
		t.Errorf("an instance without volumes is not adopted: %v", want)
	}
}
